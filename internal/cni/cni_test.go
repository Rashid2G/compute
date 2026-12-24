package cni

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
	"golang.org/x/net/dns/dnsmessage"
)

func TestDeterministicInterfaceNaming(t *testing.T) {
	longID := "01JABCDEF1234567890XYZ-super-long-sandbox-identifier-exceeding-ifnamsiz"

	br1 := BridgeName(100)
	if br1 != "cmpbr-100" {
		t.Fatalf("BridgeName(100) = %q, want cmpbr-100", br1)
	}
	brMax := BridgeName(^uint32(0))
	if len(brMax) > MaxIfNameLen {
		t.Fatalf("BridgeName(max uint32) = %q exceeds IFNAMSIZ-1 (%d)", brMax, MaxIfNameLen)
	}
	if !strings.HasPrefix(brMax, BridgePrefix) {
		t.Fatalf("BridgeName(max uint32) = %q missing prefix %q", brMax, BridgePrefix)
	}

	tap1 := TAPName(longID)
	tap2 := TAPName(longID)
	if tap1 != tap2 {
		t.Fatalf("TAPName not deterministic: %q vs %q", tap1, tap2)
	}
	if !strings.HasPrefix(tap1, TAPPrefix) {
		t.Fatalf("TAPName = %q missing prefix %q", tap1, TAPPrefix)
	}
	if len(tap1) > MaxIfNameLen {
		t.Fatalf("TAPName = %q (len %d) exceeds %d", tap1, len(tap1), MaxIfNameLen)
	}

	veth1 := VethName(longID)
	veth2 := VethName(longID)
	if veth1 != veth2 {
		t.Fatalf("VethName not deterministic: %q vs %q", veth1, veth2)
	}
	if !strings.HasPrefix(veth1, VethPrefix) {
		t.Fatalf("VethName = %q missing prefix %q", veth1, VethPrefix)
	}
	if len(veth1) > MaxIfNameLen {
		t.Fatalf("VethName = %q (len %d) exceeds %d", veth1, len(veth1), MaxIfNameLen)
	}

	if !IsComputeInterface(br1) || !IsComputeInterface(tap1) || !IsComputeInterface(veth1) {
		t.Fatalf("IsComputeInterface failed for Compute interfaces: %q %q %q", br1, tap1, veth1)
	}
	if IsComputeInterface("docker0") || IsComputeInterface("tailscale0") || IsComputeInterface("eth0") {
		t.Fatal("IsComputeInterface matched non-Compute host interface")
	}
}

func TestWireGuardKeyPairPureGo(t *testing.T) {
	priv1, pub1, err := GenerateWireGuardKeyPair()
	if err != nil {
		t.Fatalf("GenerateWireGuardKeyPair: %v", err)
	}
	priv2, pub2, err := GenerateWireGuardKeyPair()
	if err != nil {
		t.Fatalf("GenerateWireGuardKeyPair(2): %v", err)
	}
	if priv1 == priv2 || pub1 == pub2 {
		t.Fatal("expected distinct WireGuard keypairs across invocations")
	}

	privBytes, err := base64.StdEncoding.DecodeString(priv1)
	if err != nil {
		t.Fatalf("decode priv1: %v", err)
	}
	if len(privBytes) != 32 {
		t.Fatalf("priv1 decoded len = %d, want 32", len(privBytes))
	}
	// Verify RFC 7748 Curve25519 clamping bits.
	if privBytes[0]&7 != 0 {
		t.Fatalf("privBytes[0] low 3 bits not cleared: %08b", privBytes[0])
	}
	if privBytes[31]&128 != 0 {
		t.Fatalf("privBytes[31] high bit not cleared: %08b", privBytes[31])
	}
	if privBytes[31]&64 == 0 {
		t.Fatalf("privBytes[31] bit 6 not set: %08b", privBytes[31])
	}

	pubBytes, err := base64.StdEncoding.DecodeString(pub1)
	if err != nil {
		t.Fatalf("decode pub1: %v", err)
	}
	if len(pubBytes) != 32 {
		t.Fatalf("pub1 decoded len = %d, want 32", len(pubBytes))
	}

	derived, err := WireGuardPublicKey(priv1)
	if err != nil {
		t.Fatalf("WireGuardPublicKey: %v", err)
	}
	if derived != pub1 {
		t.Fatalf("WireGuardPublicKey(priv1) = %q, want %q", derived, pub1)
	}
}

type fakeWGBackend struct {
	ensured       int
	upsertedPeers []WireGuardPeer
	removedPeers  []string
	addedRoutes   []string
	deletedRoutes []string
}

func (f *fakeWGBackend) EnsureDevice(WireGuardConfig) error {
	f.ensured++
	return nil
}

func (f *fakeWGBackend) UpsertPeer(_ string, peer WireGuardPeer) error {
	f.upsertedPeers = append(f.upsertedPeers, peer)
	return nil
}

func (f *fakeWGBackend) RemovePeer(_, pubKey string) error {
	f.removedPeers = append(f.removedPeers, pubKey)
	return nil
}

func (f *fakeWGBackend) ReplaceRoute(_, cidr string) error {
	f.addedRoutes = append(f.addedRoutes, cidr)
	return nil
}

func (f *fakeWGBackend) DeleteRoute(_, cidr string) error {
	f.deletedRoutes = append(f.deletedRoutes, cidr)
	return nil
}

func (f *fakeWGBackend) DeleteDevice(string) error { return nil }

func TestWireGuardReconcilePeersAndRoaming(t *testing.T) {
	backend := &fakeWGBackend{}
	mgr, err := NewWireGuardManager(WireGuardConfig{
		AddressCIDR: "10.244.0.1/16",
	}, backend)
	if err != nil {
		t.Fatalf("NewWireGuardManager: %v", err)
	}

	_, peerPub, err := GenerateWireGuardKeyPair()
	if err != nil {
		t.Fatalf("gen peer key: %v", err)
	}

	// Initial reconcile: keepalive defaults to 25s, self peer skipped.
	err = mgr.ReconcilePeers([]WireGuardPeer{
		{
			NodeID:     "self",
			PublicKey:  mgr.PublicKey(),
			Endpoint:   "1.2.3.4:51820",
			AllowedIPs: []string{"10.244.0.1/32"},
		},
		{
			NodeID:     "laptop-a",
			PublicKey:  peerPub,
			Endpoint:   "203.0.113.10:51820",
			AllowedIPs: []string{"10.244.1.0/24", "10.99.2.0/24"},
		},
	})
	if err != nil {
		t.Fatalf("ReconcilePeers(1): %v", err)
	}
	if len(backend.upsertedPeers) != 1 {
		t.Fatalf("upsertedPeers = %d, want 1", len(backend.upsertedPeers))
	}
	if backend.upsertedPeers[0].PersistentKeepalive != 25*time.Second {
		t.Fatalf("PersistentKeepalive = %v, want 25s", backend.upsertedPeers[0].PersistentKeepalive)
	}
	if !slices.Equal(backend.addedRoutes, []string{"10.244.1.0/24", "10.99.2.0/24"}) {
		t.Fatalf("addedRoutes = %v", backend.addedRoutes)
	}

	// Endpoint roaming: laptop switches Wi-Fi IP -> updates peer in-place without RemovePeer!
	err = mgr.ReconcilePeers([]WireGuardPeer{
		{
			NodeID:     "laptop-a",
			PublicKey:  peerPub,
			Endpoint:   "198.51.100.42:51820",
			AllowedIPs: []string{"10.244.1.0/24"},
		},
	})
	if err != nil {
		t.Fatalf("ReconcilePeers(roam): %v", err)
	}
	if len(backend.removedPeers) != 0 {
		t.Fatalf("roaming unexpectedly removed peer: %v", backend.removedPeers)
	}
	if len(backend.upsertedPeers) != 2 || backend.upsertedPeers[1].Endpoint != "198.51.100.42:51820" {
		t.Fatalf("roaming did not update endpoint: %+v", backend.upsertedPeers)
	}
	if !slices.Equal(backend.deletedRoutes, []string{"10.99.2.0/24"}) {
		t.Fatalf("stale route not deleted: %v", backend.deletedRoutes)
	}

	// Remove peer completely.
	if err := mgr.ReconcilePeers(nil); err != nil {
		t.Fatalf("ReconcilePeers(empty): %v", err)
	}
	if !slices.Equal(backend.removedPeers, []string{peerPub}) {
		t.Fatalf("removedPeers = %v, want [%s]", backend.removedPeers, peerPub)
	}
}

func TestBuildRulesetPolicyCompilation(t *testing.T) {
	state := PolicyState{
		HostUplinkIface: "eth0",
		Networks: []NetworkPolicy{
			{
				NetworkID:  "net-iso",
				VNI:        10,
				BridgeName: BridgeName(10),
				CIDR:       "10.80.10.0/24",
				GatewayIP:  "10.80.10.1",
				Mode:       model.NetworkModeIsolated,
				EgressPolicy: model.EgressPolicy{
					AllowInternet: true,
					AllowLAN:      false,
					AllowIMDS:     false,
				},
			},
			{
				NetworkID:  "net-shared",
				VNI:        20,
				BridgeName: BridgeName(20),
				CIDR:       "10.80.20.0/24",
				GatewayIP:  "10.80.20.1",
				Mode:       model.NetworkModeOverlay,
				EgressPolicy: model.EgressPolicy{
					AllowInternet: false,
					AllowLAN:      true,
					AllowIMDS:     true,
				},
			},
		},
		Endpoints: []EndpointPolicy{
			{
				SandboxID:  "sb-fc-1",
				NetworkID:  "net-iso",
				BridgeName: BridgeName(10),
				IfName:     TAPName("sb-fc-1"),
				IP:         "10.80.10.2",
				MAC:        "02:00:0a:50:0a:02",
				Runtime:    model.RuntimeFirecracker,
			},
			{
				SandboxID:  "sb-pod-1",
				NetworkID:  "net-shared",
				BridgeName: BridgeName(20),
				IfName:     VethName("sb-pod-1"),
				IP:         "10.80.20.2",
				MAC:        "02:00:0a:50:14:02",
				Runtime:    model.RuntimePodman,
			},
		},
		PortForwards: []PortForwardPolicy{
			{
				ID:         "pf-1",
				Protocol:   "tcp",
				ListenPort: 8080,
				EndpointIP: "10.80.10.2",
				TargetPort: 80,
				Public:     true,
			},
		},
	}

	rs, err := BuildRuleset(state)
	if err != nil {
		t.Fatalf("BuildRuleset: %v", err)
	}

	// Verify dedicated table names only (never touching Docker/Tailscale/unrelated tables).
	if rs.InetTable != InetTableName || rs.BridgeTable != BridgeTableName {
		t.Fatalf("unexpected table names: inet=%q bridge=%q", rs.InetTable, rs.BridgeTable)
	}

	hasRule := func(rules []RuleSpec, pred func(RuleSpec) bool) bool {
		for _, r := range rules {
			if pred(r) {
				return true
			}
		}
		return false
	}

	// 1. L2 anti-spoof for both cmptap-* (Firecracker) and cmpveth-* (Podman).
	for _, ep := range state.Endpoints {
		if !hasRule(rs.L2Prerouting, func(r RuleSpec) bool {
			return r.Kind == RuleKindL2AntiSpoofMAC && r.InIface == ep.IfName && r.SrcMAC == ep.MAC && r.Action == "drop"
		}) {
			t.Fatalf("missing L2 MAC anti-spoof rule for %s", ep.IfName)
		}
		if !hasRule(rs.L2Prerouting, func(r RuleSpec) bool {
			return r.Kind == RuleKindL2AntiSpoofIP && r.InIface == ep.IfName && r.SrcIP == ep.IP && r.Action == "drop"
		}) {
			t.Fatalf("missing L2 IPv4 anti-spoof rule for %s", ep.IfName)
		}
	}

	// 2. Isolated network has L2 forward drop + L3 hairpin drop; Shared/Overlay does not.
	if !hasRule(rs.L2Forward, func(r RuleSpec) bool {
		return r.Kind == RuleKindL2PeerIsolated && r.InIface == TAPName("sb-fc-1") && r.Action == "drop"
	}) {
		t.Fatal("missing L2 isolated peer drop rule for isolated endpoint")
	}
	if hasRule(rs.L2Forward, func(r RuleSpec) bool {
		return r.InIface == VethName("sb-pod-1")
	}) {
		t.Fatal("overlay endpoint should not have L2 isolated peer drop rule")
	}
	if !hasRule(rs.InetForward, func(r RuleSpec) bool {
		return r.Kind == RuleKindForwardPeerIsolated && r.InIface == "cmpbr-10" && r.OutIface == "cmpbr-10" && r.Action == "drop"
	}) {
		t.Fatal("missing L3 isolated hairpin drop rule on cmpbr-10")
	}
	if !hasRule(rs.InetForward, func(r RuleSpec) bool {
		return r.Kind == RuleKindForwardPeerShared && r.InIface == "cmpbr-20" && r.OutIface == "cmpbr-20" && r.Action == "accept"
	}) {
		t.Fatal("missing shared/overlay intra-network accept rule on cmpbr-20")
	}
	if !hasRule(rs.InetForward, func(r RuleSpec) bool {
		return r.Kind == RuleKindForwardWGOverlay && r.InIface == "cmpbr-20" && r.OutIface == WireGuardInterfaceName && r.Action == "accept"
	}) {
		t.Fatal("missing WireGuard overlay forwarding rule on cmpbr-20")
	}

	// 3. IMDS 169.254.169.254 & RFC1918 LAN drop on net-iso, omitted on net-shared (AllowIMDS/AllowLAN=true).
	if !hasRule(rs.InetForward, func(r RuleSpec) bool {
		return r.Kind == RuleKindForwardIMDSDrop && r.InIface == "cmpbr-10" && r.DstCIDR == IMDSHostCIDR && r.Action == "drop"
	}) {
		t.Fatal("missing IMDS 169.254.169.254/32 drop rule on cmpbr-10")
	}
	for _, lan := range RFC1918CIDRs {
		if !hasRule(rs.InetForward, func(r RuleSpec) bool {
			return r.Kind == RuleKindForwardRFC1918Drop && r.InIface == "cmpbr-10" && r.DstCIDR == lan && r.Action == "drop"
		}) {
			t.Fatalf("missing RFC1918 drop rule for %s on cmpbr-10", lan)
		}
	}
	if hasRule(rs.InetForward, func(r RuleSpec) bool {
		return (r.Kind == RuleKindForwardIMDSDrop || r.Kind == RuleKindForwardRFC1918Drop) && r.InIface == "cmpbr-20"
	}) {
		t.Fatal("net-shared with AllowIMDS=true and AllowLAN=true should not have IMDS/RFC1918 drops")
	}

	// 4. Host input guard: gateway DNS allowed, other host ports dropped.
	if !hasRule(rs.InetInput, func(r RuleSpec) bool {
		return r.Kind == RuleKindInputGatewayDNS && r.InIface == "cmpbr-10" && r.DstIP == "10.80.10.1" && r.DstPort == 53
	}) {
		t.Fatal("missing gateway DNS allow rule in input chain")
	}
	if !hasRule(rs.InetInput, func(r RuleSpec) bool {
		return r.Kind == RuleKindInputDropHost && r.InIface == "cmpbr-*" && r.Action == "drop"
	}) {
		t.Fatal("missing host bridge daemon port drop rule in input chain")
	}

	// 5. Masquerade NAT only for AllowInternet=true network (net-iso).
	if !hasRule(rs.InetPostrouting, func(r RuleSpec) bool {
		return r.Kind == RuleKindNATMasquerade && r.SrcCIDR == "10.80.10.0/24" && r.OutIface == "eth0"
	}) {
		t.Fatal("missing masquerade NAT rule for net-iso")
	}
	if hasRule(rs.InetPostrouting, func(r RuleSpec) bool {
		return r.SrcCIDR == "10.80.20.0/24"
	}) {
		t.Fatal("net-shared (AllowInternet=false) should not have masquerade rule")
	}

	// 6. DNAT port-forward in inet compute_cni prerouting + forward allow.
	if !hasRule(rs.InetPrerouting, func(r RuleSpec) bool {
		return r.Kind == RuleKindNATDNAT && r.Table == InetTableName &&
			r.Protocol == "tcp" && r.DstPort == 8080 && r.TargetIP == "10.80.10.2" && r.TargetPort == 80
	}) {
		t.Fatal("missing DNAT port-forward rule in inet compute_cni prerouting")
	}
	if !hasRule(rs.InetForward, func(r RuleSpec) bool {
		return r.Kind == RuleKindForwardDNATAllow && r.DstIP == "10.80.10.2" && r.DstPort == 80
	}) {
		t.Fatal("missing forward allow rule for DNAT port-forward")
	}
}

func TestBridgeDNSScopedLoopbackUDPAndTCP(t *testing.T) {
	// Refuse wildcard bind addresses so BridgeDNS never collides with EdgeDNS or systemd-resolved.
	for _, bad := range []string{"", "0.0.0.0", "::"} {
		if _, err := NewBridgeDNSServer(BridgeDNSConfig{GatewayIP: bad}); err == nil {
			t.Fatalf("NewBridgeDNSServer(%q) succeeded, want error", bad)
		}
	}

	srv, err := NewBridgeDNSServer(BridgeDNSConfig{
		GatewayIP:      "127.0.0.1",
		NetworkName:    "mesh-net",
		DNSZone:        "dev.compute.internal",
		AllowInternet:  false,
		AllowEphemeral: true,
	})
	if err != nil {
		t.Fatalf("NewBridgeDNSServer: %v", err)
	}
	srv.UpdateRecords("mesh-net", "dev.compute.internal", []DNSRecord{
		{SandboxName: "web-local", IP: "10.80.20.2"},
		{SandboxName: "db-remote", IP: "10.80.20.15"}, // cross-node WireGuard peer
	}, false)

	if err := srv.Start(0, true); err != nil {
		t.Fatalf("BridgeDNSServer.Start: %v", err)
	}
	defer srv.Close()

	// Verify bound strictly to 127.0.0.1, not 0.0.0.0.
	if !strings.HasPrefix(srv.UDPAddr(), "127.0.0.1:") || !strings.HasPrefix(srv.TCPAddr(), "127.0.0.1:") {
		t.Fatalf("unexpected bind addresses: udp=%s tcp=%s", srv.UDPAddr(), srv.TCPAddr())
	}

	// Query local record over UDP via <sandbox>.<network>.internal.
	resp := queryDNSUDP(t, srv.UDPAddr(), "web-local.mesh-net.internal.", dnsmessage.TypeA)
	if resp.Header.RCode != dnsmessage.RCodeSuccess || len(resp.Answers) != 1 {
		t.Fatalf("UDP local query failed: rcode=%v answers=%d", resp.Header.RCode, len(resp.Answers))
	}
	gotLocal := net.IP(resp.Answers[0].Body.(*dnsmessage.AResource).A[:]).String()
	if gotLocal != "10.80.20.2" {
		t.Fatalf("web-local.mesh-net.internal = %s, want 10.80.20.2", gotLocal)
	}

	// Query cross-node remote WireGuard peer record over TCP via <sandbox>.local.
	respTCP := queryDNSTCP(t, srv.TCPAddr(), "db-remote.local.", dnsmessage.TypeA)
	if respTCP.Header.RCode != dnsmessage.RCodeSuccess || len(respTCP.Answers) != 1 {
		t.Fatalf("TCP remote peer query failed: rcode=%v answers=%d", respTCP.Header.RCode, len(respTCP.Answers))
	}
	gotRemote := net.IP(respTCP.Answers[0].Body.(*dnsmessage.AResource).A[:]).String()
	if gotRemote != "10.80.20.15" {
		t.Fatalf("db-remote.local = %s, want 10.80.20.15", gotRemote)
	}

	// Query custom DNSZone.
	respZone := queryDNSUDP(t, srv.UDPAddr(), "db-remote.dev.compute.internal.", dnsmessage.TypeA)
	if respZone.Header.RCode != dnsmessage.RCodeSuccess || len(respZone.Answers) != 1 {
		t.Fatalf("custom zone query failed: rcode=%v answers=%d", respZone.Header.RCode, len(respZone.Answers))
	}

	// Unknown internal name -> NXDOMAIN.
	respNX := queryDNSUDP(t, srv.UDPAddr(), "missing.mesh-net.internal.", dnsmessage.TypeA)
	if respNX.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("unknown internal name rcode = %v, want NXDOMAIN", respNX.Header.RCode)
	}

	// External query with AllowInternet=false -> REFUSED.
	respRefused := queryDNSUDP(t, srv.UDPAddr(), "example.com.", dnsmessage.TypeA)
	if respRefused.Header.RCode != dnsmessage.RCodeRefused {
		t.Fatalf("external query when AllowInternet=false rcode = %v, want REFUSED", respRefused.Header.RCode)
	}
}

func packDNSQuery(t *testing.T, name string, qtype dnsmessage.Type) []byte {
	t.Helper()
	n, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatalf("NewName(%q): %v", name, err)
	}
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: 42, RecursionDesired: true},
		Questions: []dnsmessage.Question{
			{Name: n, Type: qtype, Class: dnsmessage.ClassINET},
		},
	}
	raw, err := msg.Pack()
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	return raw
}

func queryDNSUDP(t *testing.T, addr, name string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	conn, err := net.DialTimeout("udp4", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial udp %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write(packDNSQuery(t, name, qtype)); err != nil {
		t.Fatalf("udp write: %v", err)
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("udp read: %v", err)
	}
	var resp dnsmessage.Message
	if err := resp.Unpack(buf[:n]); err != nil {
		t.Fatalf("udp unpack: %v", err)
	}
	return resp
}

func queryDNSTCP(t *testing.T, addr, name string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	q := packDNSQuery(t, name, qtype)
	frame := make([]byte, 2+len(q))
	frame[0] = byte(len(q) >> 8)
	frame[1] = byte(len(q))
	copy(frame[2:], q)
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("tcp write: %v", err)
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		t.Fatalf("tcp read len: %v", err)
	}
	rlen := int(lenBuf[0])<<8 | int(lenBuf[1])
	respBuf := make([]byte, rlen)
	if _, err := io.ReadFull(conn, respBuf); err != nil {
		t.Fatalf("tcp read body: %v", err)
	}
	var resp dnsmessage.Message
	if err := resp.Unpack(respBuf); err != nil {
		t.Fatalf("tcp unpack: %v", err)
	}
	return resp
}

type fakeNetlink struct {
	bridges map[uint32]string
	taps    map[string]string
	veths   map[string]string
	deleted []string
}

func newFakeNetlink() *fakeNetlink {
	return &fakeNetlink{
		bridges: make(map[uint32]string),
		taps:    make(map[string]string),
		veths:   make(map[string]string),
	}
}

func (f *fakeNetlink) EnsureBridge(vni uint32, _ string, _ int) (string, error) {
	name := BridgeName(vni)
	f.bridges[vni] = name
	return name, nil
}

func (f *fakeNetlink) DeleteBridge(vni uint32) error {
	name := BridgeName(vni)
	delete(f.bridges, vni)
	f.deleted = append(f.deleted, name)
	return nil
}

func (f *fakeNetlink) EnsureTAP(sandboxID, bridgeName string, _ int) (string, error) {
	name := TAPName(sandboxID)
	f.taps[name] = bridgeName
	return name, nil
}

func (f *fakeNetlink) EnsureVethPair(sandboxID, bridgeName string, _ int, _, _, _ string, _ int) (string, error) {
	name := VethName(sandboxID)
	f.veths[name] = bridgeName
	return name, nil
}

func (f *fakeNetlink) DeleteInterface(name string) error {
	delete(f.taps, name)
	delete(f.veths, name)
	f.deleted = append(f.deleted, name)
	return nil
}

func (f *fakeNetlink) ListComputeInterfaces() ([]string, error) {
	var out []string
	for _, b := range f.bridges {
		out = append(out, b)
	}
	for t := range f.taps {
		out = append(out, t)
	}
	for v := range f.veths {
		out = append(out, v)
	}
	slices.Sort(out)
	return out, nil
}

type fakeFirewall struct {
	lastState PolicyState
	applies   int
	flushed   int
}

func (f *fakeFirewall) Apply(state PolicyState) error {
	if _, err := BuildRuleset(state); err != nil {
		return err
	}
	f.lastState = state
	f.applies++
	return nil
}

func (f *fakeFirewall) FlushTable() error {
	f.flushed++
	return nil
}

func TestManagerReconcileAndClose(t *testing.T) {
	nl := newFakeNetlink()
	fw := &fakeFirewall{}
	wgBackend := &fakeWGBackend{}
	wgMgr, err := NewWireGuardManager(WireGuardConfig{}, wgBackend)
	if err != nil {
		t.Fatalf("NewWireGuardManager: %v", err)
	}

	mgr, err := NewManager(ManagerConfig{
		Netlink:      nl,
		Firewall:     fw,
		WireGuard:    wgMgr,
		DisableDNS:   true,
		FlushOnClose: true,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	_, peerPub, _ := GenerateWireGuardKeyPair()
	state := DesiredState{
		NodeID:          "node-1",
		HostUplinkIface: "eth0",
		Networks: []model.Network{
			{
				ObjectMeta: model.ObjectMeta{ID: "net-1", Name: "app"},
				Spec: model.NetworkSpec{
					CIDR:    "10.80.1.0/24",
					Gateway: "10.80.1.1",
					VNI:     101,
					Mode:    model.NetworkModeOverlay,
					EgressPolicy: model.EgressPolicy{
						AllowInternet: true,
					},
				},
			},
		},
		Endpoints: []model.NetworkEndpoint{
			{
				ObjectMeta: model.ObjectMeta{ID: "ep-1"},
				Spec: model.NetworkEndpointSpec{
					SandboxID: "sb-fc",
					NetworkID: "net-1",
					IP:        "10.80.1.2",
					MAC:       "02:00:0a:50:01:02",
				},
			},
		},
		LocalEndpoints: []LocalEndpointAttachment{
			{
				SandboxID: "sb-fc",
				NetworkID: "net-1",
				Runtime:   model.RuntimeFirecracker,
				IP:        "10.80.1.2",
				MAC:       "02:00:0a:50:01:02",
			},
			{
				SandboxID: "sb-pod",
				NetworkID: "net-1",
				Runtime:   model.RuntimePodman,
				NetnsPID:  12345,
				IP:        "10.80.1.3",
				MAC:       "02:00:0a:50:01:03",
			},
		},
		PortForwards: []model.PortForward{
			{
				ObjectMeta: model.ObjectMeta{ID: "pf-1"},
				Spec: model.PortForwardSpec{
					SandboxID:  "sb-fc",
					Protocol:   "tcp",
					ListenPort: 9090,
					TargetPort: 8080,
					Public:     true,
				},
			},
		},
		WireGuardPeers: []WireGuardPeer{
			{
				NodeID:     "node-2",
				PublicKey:  peerPub,
				Endpoint:   "203.0.113.5:51820",
				AllowedIPs: []string{"10.244.2.0/24"},
			},
		},
	}

	if err := mgr.Reconcile(context.Background(), state); err != nil {
		t.Fatalf("Manager.Reconcile: %v", err)
	}
	if fw.applies != 1 {
		t.Fatalf("firewall applies = %d, want 1", fw.applies)
	}
	if len(fw.lastState.Endpoints) != 2 || len(fw.lastState.PortForwards) != 1 {
		t.Fatalf("unexpected policy state: endpoints=%d portForwards=%d", len(fw.lastState.Endpoints), len(fw.lastState.PortForwards))
	}
	if tap, ok := mgr.HostInterface("sb-fc"); !ok || !strings.HasPrefix(tap, TAPPrefix) {
		t.Fatalf("expected cmptap-* for sb-fc, got %q (ok=%v)", tap, ok)
	}
	if veth, ok := mgr.HostInterface("sb-pod"); !ok || !strings.HasPrefix(veth, VethPrefix) {
		t.Fatalf("expected cmpveth-* for sb-pod, got %q (ok=%v)", veth, ok)
	}

	// Reconcile with empty state -> prunes stale interfaces and bridge.
	if err := mgr.Reconcile(context.Background(), DesiredState{NodeID: "node-1"}); err != nil {
		t.Fatalf("Manager.Reconcile(empty): %v", err)
	}
	if len(nl.bridges) != 0 || len(nl.taps) != 0 || len(nl.veths) != 0 {
		t.Fatalf("stale interfaces not pruned: bridges=%v taps=%v veths=%v", nl.bridges, nl.taps, nl.veths)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Manager.Close: %v", err)
	}
	if fw.flushed != 1 {
		t.Fatalf("expected FlushTable on Close, flushed=%d", fw.flushed)
	}
}

func TestManagerAutoWireGuardKeyPersistenceAndZeroPeers(t *testing.T) {
	stateDir := t.TempDir()
	nl := newFakeNetlink()
	fw := &fakeFirewall{}
	wgBackend := &fakeWGBackend{}

	mgr1, err := NewManager(ManagerConfig{
		StateDir:         stateDir,
		NodeID:           "nod_alpha",
		Netlink:          nl,
		Firewall:         fw,
		WireGuardBackend: wgBackend,
		DisableDNS:       true,
	})
	if err != nil {
		t.Fatalf("NewManager(1): %v", err)
	}
	pub1 := mgr1.WireGuardPublicKey()
	if pub1 == "" {
		t.Fatal("expected auto-generated WireGuardPublicKey")
	}
	if got, want := mgr1.WireGuardMeshCIDR(), WireGuardMeshIP("nod_alpha"); got != want {
		t.Fatalf("WireGuardMeshCIDR = %q, want %q", got, want)
	}
	if !strings.HasPrefix(mgr1.WireGuardMeshCIDR(), "10.244.") || !strings.HasSuffix(mgr1.WireGuardMeshCIDR(), "/16") {
		t.Fatalf("unexpected mesh CIDR format: %q", mgr1.WireGuardMeshCIDR())
	}

	// Reconcile with 0 peers must still bring up wg-compute.
	if err := mgr1.Reconcile(context.Background(), DesiredState{NodeID: "nod_alpha"}); err != nil {
		t.Fatalf("Reconcile(0 peers): %v", err)
	}
	if wgBackend.ensured != 1 {
		t.Fatalf("expected EnsureDevice called with 0 peers, got %d", wgBackend.ensured)
	}

	// Second manager with the same StateDir must reload the persisted keypair.
	mgr2, err := NewManager(ManagerConfig{
		StateDir:         stateDir,
		NodeID:           "nod_alpha",
		Netlink:          newFakeNetlink(),
		Firewall:         &fakeFirewall{},
		WireGuardBackend: &fakeWGBackend{},
		DisableDNS:       true,
	})
	if err != nil {
		t.Fatalf("NewManager(2): %v", err)
	}
	if mgr2.WireGuardPublicKey() != pub1 {
		t.Fatalf("persisted WireGuardPublicKey mismatch: got %q want %q", mgr2.WireGuardPublicKey(), pub1)
	}
}
