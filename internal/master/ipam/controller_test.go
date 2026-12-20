package ipam

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
)

func newTestController(t *testing.T) (*Controller, *db.Store) {
	t.Helper()
	store, err := db.NewStore(filepath.Join(t.TempDir(), "ipam.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewController(store), store
}

func TestCreateNetwork_AutoCarveAndValidation(t *testing.T) {
	ctx := context.Background()
	ctrl, _ := newTestController(t)

	net1, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID:    "usr_alice",
		Name:       "dev-net",
		DNSEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreateNetwork net1: %v", err)
	}
	if net1.CIDR != "10.64.0.0/24" || net1.GatewayIP != "10.64.0.1" || net1.VNI != 1 || net1.EgressMode != "nat" || !net1.DNSEnabled {
		t.Fatalf("unexpected net1: %+v", net1)
	}

	net2, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID:    "usr_bob",
		Name:       "prod-net",
		EgressMode: "none",
	})
	if err != nil {
		t.Fatalf("CreateNetwork net2: %v", err)
	}
	if net2.CIDR != "10.64.1.0/24" || net2.GatewayIP != "10.64.1.1" || net2.VNI != 2 || net2.EgressMode != "none" {
		t.Fatalf("unexpected net2: %+v", net2)
	}

	// Invalid names and egress modes rejected.
	for _, badName := range []string{"", "-lead", "UPPER", "has_underscore", strings.Repeat("a", 64)} {
		if _, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{OwnerID: "usr_alice", Name: badName}); err == nil {
			t.Fatalf("expected error for invalid network name %q", badName)
		}
	}
	if _, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{OwnerID: "usr_alice", Name: "bad-egress", EgressMode: "bridge"}); err == nil {
		t.Fatalf("expected error for invalid egress_mode")
	}

	// Invalid custom prefix lengths and IPv6 rejected.
	for _, badCIDR := range []string{"10.20.0.0/15", "10.20.0.0/30", "10.20.0.0/32", "fd00::/64", "not-a-cidr"} {
		if _, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{OwnerID: "usr_alice", Name: "bad-cidr", CIDR: badCIDR}); err == nil {
			t.Fatalf("expected error for invalid CIDR %q", badCIDR)
		}
	}

	// Host-bit CIDR normalized to network address.
	net3, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID: "usr_alice",
		Name:    "norm-net",
		CIDR:    "10.80.5.42/24",
	})
	if err != nil {
		t.Fatalf("CreateNetwork normalized CIDR: %v", err)
	}
	if net3.CIDR != "10.80.5.0/24" || net3.GatewayIP != "10.80.5.1" {
		t.Fatalf("expected normalized 10.80.5.0/24 gw 10.80.5.1, got %+v", net3)
	}
}

func TestCreateNetwork_ClusterWideOverlapRejection(t *testing.T) {
	ctx := context.Background()
	ctrl, _ := newTestController(t)

	// Owner A claims 10.70.0.0/23 (covers 10.70.0.0/24 and 10.70.1.0/24).
	if _, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID: "usr_alice",
		Name:    "alice-net",
		CIDR:    "10.70.0.0/23",
	}); err != nil {
		t.Fatalf("create alice-net: %v", err)
	}

	// Owner B cannot overlap via exact match, subnet, or supernet.
	for _, tc := range []struct {
		name string
		cidr string
	}{
		{"exact", "10.70.0.0/23"},
		{"subnet", "10.70.1.0/24"},
		{"supernet", "10.70.0.0/22"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
				OwnerID: "usr_bob",
				Name:    "bob-" + tc.name,
				CIDR:    tc.cidr,
			})
			if !errors.Is(err, ErrCIDROverlap) {
				t.Fatalf("expected ErrCIDROverlap for %s (%s), got %v", tc.name, tc.cidr, err)
			}
		})
	}

	// Auto-carving skips a custom /23 placed inside the default supernet.
	if _, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID: "usr_alice",
		Name:    "custom-in-supernet",
		CIDR:    "10.64.0.0/23",
	}); err != nil {
		t.Fatalf("create custom-in-supernet: %v", err)
	}
	autoNet, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID: "usr_bob",
		Name:    "bob-auto",
	})
	if err != nil {
		t.Fatalf("create bob-auto: %v", err)
	}
	if autoNet.CIDR != "10.64.2.0/24" {
		t.Fatalf("expected auto-carved CIDR to skip 10.64.0.0/23 and pick 10.64.2.0/24, got %s", autoNet.CIDR)
	}
}

func TestAllocateIP_IdempotentExhaustionReleaseReuseAndVNISaltedMAC(t *testing.T) {
	ctx := context.Background()
	ctrl, _ := newTestController(t)

	// /29 has 8 addresses: .0 net, .1 gw, .2-.6 usable (5 hosts), .7 broadcast.
	net, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID: "usr_alice",
		Name:    "tiny",
		CIDR:    "10.90.0.0/29",
	})
	if err != nil {
		t.Fatalf("CreateNetwork tiny: %v", err)
	}

	// Allocate first IP and check idempotency.
	a1, err := ctrl.AllocateIP(ctx, net.ID, "vm-1", "node-a")
	if err != nil {
		t.Fatalf("AllocateIP vm-1: %v", err)
	}
	if a1.IP != "10.90.0.2" {
		t.Fatalf("expected first host IP 10.90.0.2, got %s", a1.IP)
	}
	a1Again, err := ctrl.AllocateIP(ctx, net.ID, "vm-1", "node-a")
	if err != nil {
		t.Fatalf("AllocateIP idempotent vm-1: %v", err)
	}
	if a1Again.ID != a1.ID || a1Again.IP != a1.IP || a1Again.MAC != a1.MAC {
		t.Fatalf("expected idempotent allocation, got %+v vs %+v", a1Again, a1)
	}

	// Verify VNI-salted locally administered unicast MAC and non-IPv4 derivation.
	seenMACs := map[string]struct{}{a1.MAC: {}}
	assertVNISaltedMAC(t, a1.MAC, a1.IP, net.VNI)

	for i := 2; i <= 5; i++ {
		vmID := fmt.Sprintf("vm-%d", i)
		alloc, err := ctrl.AllocateIP(ctx, net.ID, vmID, "node-a")
		if err != nil {
			t.Fatalf("AllocateIP %s: %v", vmID, err)
		}
		assertVNISaltedMAC(t, alloc.MAC, alloc.IP, net.VNI)
		if _, dup := seenMACs[alloc.MAC]; dup {
			t.Fatalf("duplicate MAC %s generated", alloc.MAC)
		}
		seenMACs[alloc.MAC] = struct{}{}
	}

	// Subnet is now full (.2..6).
	if _, err := ctrl.AllocateIP(ctx, net.ID, "vm-6", "node-a"); !errors.Is(err, ErrSubnetExhausted) {
		t.Fatalf("expected ErrSubnetExhausted, got %v", err)
	}

	// Release vm-3 and verify its IP is reused.
	if err := ctrl.ReleaseIP(ctx, "vm-3"); err != nil {
		t.Fatalf("ReleaseIP vm-3: %v", err)
	}
	reused, err := ctrl.AllocateIP(ctx, net.ID, "vm-6", "node-a")
	if err != nil {
		t.Fatalf("AllocateIP vm-6 after release: %v", err)
	}
	if reused.IP != "10.90.0.4" {
		t.Fatalf("expected released IP 10.90.0.4 to be reused, got %s", reused.IP)
	}
	assertVNISaltedMAC(t, reused.MAC, reused.IP, net.VNI)

	// Cross-network allocation for a VM already allocated fails.
	otherNet, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{OwnerID: "usr_alice", Name: "other"})
	if err != nil {
		t.Fatalf("CreateNetwork other: %v", err)
	}
	if _, err := ctrl.AllocateIP(ctx, otherNet.ID, "vm-1", "node-b"); err == nil {
		t.Fatalf("expected error allocating vm-1 on a second network")
	}
}

func assertVNISaltedMAC(t *testing.T, mac, ip string, vni int) {
	t.Helper()
	parts := strings.Split(mac, ":")
	if len(parts) != 6 {
		t.Fatalf("invalid MAC format %q", mac)
	}
	raw, err := hex.DecodeString(strings.Join(parts, ""))
	if err != nil || len(raw) != 6 {
		t.Fatalf("failed to decode MAC %q: %v", mac, err)
	}
	if raw[0] != 0x02 {
		t.Fatalf("expected locally administered unicast first byte 0x02 in %q, got 0x%02x", mac, raw[0])
	}
	wantB1 := byte((vni >> 8) & 0xff)
	wantB2 := byte(vni & 0xff)
	if raw[1] != wantB1 || raw[2] != wantB2 {
		t.Fatalf("expected VNI %d bytes %02x:%02x in MAC %q, got %02x:%02x", vni, wantB1, wantB2, mac, raw[1], raw[2])
	}
	// Suffix must not literally encode the IPv4 octets.
	addr := netip.MustParseAddr(ip).As4()
	if raw[2] == addr[0] && raw[3] == addr[1] && raw[4] == addr[2] && raw[5] == addr[3] {
		t.Fatalf("MAC %q appears derived directly from IPv4 %s", mac, ip)
	}
}

func TestDeleteNetwork_RefusesWhenInUse(t *testing.T) {
	ctx := context.Background()
	ctrl, _ := newTestController(t)

	net, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{OwnerID: "usr_alice", Name: "active-net"})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	if _, err := ctrl.AllocateIP(ctx, net.ID, "vm-1", "node-1"); err != nil {
		t.Fatalf("AllocateIP: %v", err)
	}

	if err := ctrl.DeleteNetwork(ctx, "usr_alice", "active-net", false); !errors.Is(err, ErrNetworkInUse) {
		t.Fatalf("expected ErrNetworkInUse, got %v", err)
	}

	// Force delete removes network and cascades allocations.
	if err := ctrl.DeleteNetwork(ctx, "usr_alice", "active-net", true); err != nil {
		t.Fatalf("force DeleteNetwork: %v", err)
	}
	got, err := ctrl.GetNetwork(ctx, "usr_alice", net.ID)
	if err != nil || got != nil {
		t.Fatalf("expected network deleted, got %+v err=%v", got, err)
	}
	allocs, err := ctrl.ListAllocations(ctx, net.ID)
	if err != nil || len(allocs) != 0 {
		t.Fatalf("expected allocations deleted, got %d err=%v", len(allocs), err)
	}
}

func TestPinnedNodeForNetworkAndBuildDNSRecords(t *testing.T) {
	ctx := context.Background()
	ctrl, store := newTestController(t)

	net, err := ctrl.CreateNetwork(ctx, CreateNetworkRequest{
		OwnerID:    "usr_alice",
		Name:       "app-mesh",
		DNSEnabled: true,
	})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}

	// Empty network has no pinned node.
	node, err := ctrl.PinnedNodeForNetwork(ctx, net.ID)
	if err != nil || node != "" {
		t.Fatalf("expected empty pinned node, got %q (err=%v)", node, err)
	}

	for _, vm := range []*db.VM{
		{ID: "vm-api", InternalID: "ins_api", Name: "api", OwnerID: "usr_alice", Status: db.StatusRunning, NetworkID: net.ID},
		{ID: "vm-db", InternalID: "ins_db", Name: "db", OwnerID: "usr_alice", Status: db.StatusRunning, NetworkID: net.ID},
	} {
		if err := store.SaveVM(ctx, vm); err != nil {
			t.Fatalf("SaveVM %s: %v", vm.Name, err)
		}
	}

	a1, err := ctrl.AllocateIP(ctx, net.ID, "ins_api", "worker-2")
	if err != nil {
		t.Fatalf("AllocateIP api: %v", err)
	}
	a2, err := ctrl.AllocateIP(ctx, net.ID, "ins_db", "worker-2")
	if err != nil {
		t.Fatalf("AllocateIP db: %v", err)
	}

	node, err = ctrl.PinnedNodeForNetwork(ctx, net.ID)
	if err != nil || node != "worker-2" {
		t.Fatalf("expected pinned node worker-2, got %q (err=%v)", node, err)
	}

	netName, records, err := ctrl.BuildDNSRecords(ctx, net.ID)
	if err != nil {
		t.Fatalf("BuildDNSRecords: %v", err)
	}
	if netName != "app-mesh" {
		t.Fatalf("expected network name app-mesh, got %q", netName)
	}
	if records["api"] != a1.IP || records["db"] != a2.IP || len(records) != 2 {
		t.Fatalf("unexpected DNS records: %+v (want api=%s db=%s)", records, a1.IP, a2.IP)
	}
}

func TestMigrateLegacyAccountVMs_IdempotentAndPreservesIsolated(t *testing.T) {
	ctx := context.Background()
	ctrl, store := newTestController(t)

	vms := []*db.VM{
		{ID: "alice-1", InternalID: "ins_a1", Name: "alice-1", OwnerID: "usr_alice", Status: db.StatusRunning, IPAddress: "172.16.0.10", NetworkIsolation: db.NetworkIsolationAccount},
		{ID: "alice-2", InternalID: "ins_a2", Name: "alice-2", OwnerID: "usr_alice", Status: db.StatusRunning, IPAddress: "172.16.0.11", NetworkIsolation: db.NetworkIsolationAccount},
		{ID: "alice-iso", InternalID: "ins_ai", Name: "alice-iso", OwnerID: "usr_alice", Status: db.StatusRunning, IPAddress: "172.16.0.12", NetworkIsolation: ""},
		{ID: "bob-1", InternalID: "ins_b1", Name: "bob-1", OwnerID: "usr_bob", Status: db.StatusRunning, IPAddress: "172.16.0.13", NetworkIsolation: db.NetworkIsolationAccount},
	}
	for _, vm := range vms {
		if err := store.SaveVM(ctx, vm); err != nil {
			t.Fatalf("SaveVM %s: %v", vm.ID, err)
		}
	}

	migrated, err := ctrl.MigrateLegacyAccountVMs(ctx)
	if err != nil {
		t.Fatalf("MigrateLegacyAccountVMs: %v", err)
	}
	if migrated != 3 {
		t.Fatalf("expected 3 migrated VMs, got %d", migrated)
	}

	aliceNet, err := ctrl.GetNetwork(ctx, "usr_alice", LegacyAccountNetworkName)
	if err != nil || aliceNet == nil {
		t.Fatalf("expected alice legacy-account network, got %+v err=%v", aliceNet, err)
	}
	bobNet, err := ctrl.GetNetwork(ctx, "usr_bob", LegacyAccountNetworkName)
	if err != nil || bobNet == nil {
		t.Fatalf("expected bob legacy-account network, got %+v err=%v", bobNet, err)
	}
	if aliceNet.CIDR == bobNet.CIDR || aliceNet.VNI == bobNet.VNI {
		t.Fatalf("expected distinct CIDR/VNI per owner, got alice=%+v bob=%+v", aliceNet, bobNet)
	}

	// Verify alice-1 and alice-2 are attached to aliceNet while alice-iso stays isolated with empty network_id.
	a1, _ := store.GetVM(ctx, "ins_a1")
	a2, _ := store.GetVM(ctx, "ins_a2")
	ai, _ := store.GetVM(ctx, "ins_ai")
	b1, _ := store.GetVM(ctx, "ins_b1")
	if a1.NetworkID != aliceNet.ID || a2.NetworkID != aliceNet.ID || a1.IPAddress != "172.16.0.10" {
		t.Fatalf("unexpected migrated alice VMs: a1=%+v a2=%+v", a1, a2)
	}
	if ai.NetworkIsolation != db.NetworkIsolationIsolated || ai.NetworkID != "" {
		t.Fatalf("expected alice-iso to remain isolated with no network_id, got %+v", ai)
	}
	if b1.NetworkID != bobNet.ID {
		t.Fatalf("expected bob-1 attached to bob legacy-account network, got %+v", b1)
	}

	// Verify ListNetworkVMs returns alice's 2 VMs.
	netVMs, err := store.ListNetworkVMs(ctx, aliceNet.ID)
	if err != nil || len(netVMs) != 2 {
		t.Fatalf("expected 2 VMs in aliceNet, got %d (err=%v)", len(netVMs), err)
	}

	// Second run is idempotent.
	migratedAgain, err := ctrl.MigrateLegacyAccountVMs(ctx)
	if err != nil || migratedAgain != 0 {
		t.Fatalf("expected second migration run to migrate 0 VMs, got %d (err=%v)", migratedAgain, err)
	}
}
