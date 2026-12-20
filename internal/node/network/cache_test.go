package network

import (
	"os"
	"testing"
)

func TestLocalStateCache_SaveReloadAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := StateCachePath(dir)

	cache := NewLocalStateCache(path)
	if err := cache.Load(); err != nil {
		t.Fatalf("Load on missing file should succeed: %v", err)
	}

	nw := CachedNetwork{
		ID:         "net-1",
		Name:       "app-net",
		CIDR:       "10.64.1.0/24",
		GatewayIP:  "10.64.1.1",
		VNI:        4096,
		EgressMode: "nat",
		DNSEnabled: true,
		DNSRecords: map[string]string{"db": "10.64.1.10"},
	}
	if err := cache.UpsertNetwork(nw); err != nil {
		t.Fatalf("UpsertNetwork: %v", err)
	}
	// Mutating caller map must not affect cached state.
	nw.DNSRecords["db"] = "mutated"

	alloc := CachedAllocation{
		VMID:      "vm-1",
		NetworkID: "net-1",
		IP:        "10.64.1.10",
		MAC:       "06:00:ac:10:00:10",
		TapOrVeth: TAPName("vm-1"),
	}
	if err := cache.UpsertAllocation(alloc); err != nil {
		t.Fatalf("UpsertAllocation: %v", err)
	}

	peers := []WGPeer{{
		PublicKey:  "peer-pub-1",
		Endpoint:   "198.51.100.5:51820",
		AllowedIPs: []string{"10.64.1.20/32"},
	}}
	if err := cache.SetWGPeers(peers); err != nil {
		t.Fatalf("SetWGPeers: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("expected cache file mode 0600, got %o", perm)
	}

	// Simulate worker restart with a fresh cache instance.
	reloaded := NewLocalStateCache(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("Load reloaded: %v", err)
	}

	gotNet, ok := reloaded.GetNetwork("net-1")
	if !ok {
		t.Fatal("expected net-1 after reload")
	}
	if gotNet.DNSRecords["db"] != "10.64.1.10" || gotNet.VNI != 4096 || !gotNet.DNSEnabled {
		t.Errorf("unexpected reloaded network: %+v", gotNet)
	}

	gotAlloc, ok := reloaded.GetAllocation("vm-1")
	if !ok || gotAlloc != alloc {
		t.Errorf("unexpected reloaded allocation: ok=%v got=%+v want=%+v", ok, gotAlloc, alloc)
	}

	snap := reloaded.Snapshot()
	if len(snap.WGPeers) != 1 || snap.WGPeers[0].PublicKey != "peer-pub-1" {
		t.Errorf("unexpected reloaded WG peers: %+v", snap.WGPeers)
	}
}

func TestLocalStateCache_Prune(t *testing.T) {
	dir := t.TempDir()
	path := StateCachePath(dir)
	cache := NewLocalStateCache(path)

	_ = cache.UpsertNetwork(CachedNetwork{ID: "net-keep", Name: "keep"})
	_ = cache.UpsertNetwork(CachedNetwork{ID: "net-drop", Name: "drop"})
	_ = cache.UpsertAllocation(CachedAllocation{VMID: "vm-keep", NetworkID: "net-keep", IP: "10.64.1.2"})
	_ = cache.UpsertAllocation(CachedAllocation{VMID: "vm-stale", NetworkID: "net-keep", IP: "10.64.1.3"})
	_ = cache.UpsertAllocation(CachedAllocation{VMID: "vm-orphan", NetworkID: "net-drop", IP: "10.64.2.2"})

	prunedNets, prunedAllocs, err := cache.Prune(
		map[string]struct{}{"net-keep": {}},
		map[string]struct{}{"vm-keep": {}, "vm-orphan": {}},
	)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if prunedNets != 1 || prunedAllocs != 2 {
		t.Fatalf("expected prunedNets=1 prunedAllocs=2, got %d %d", prunedNets, prunedAllocs)
	}

	// Reload from disk to verify atomic persistence of pruned state.
	reloaded := NewLocalStateCache(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("Load after prune: %v", err)
	}
	snap := reloaded.Snapshot()
	if len(snap.Networks) != 1 {
		t.Errorf("expected 1 network after prune, got %d", len(snap.Networks))
	}
	if len(snap.Allocations) != 1 {
		t.Errorf("expected 1 allocation after prune, got %d", len(snap.Allocations))
	}
	if _, ok := snap.Allocations["vm-keep"]; !ok {
		t.Error("expected vm-keep to survive prune")
	}
}
