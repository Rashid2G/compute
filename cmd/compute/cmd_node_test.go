package main

import (
	"testing"
)

func TestParseNodeJoinedEvent_TopLevelInviteIDAndHardwareSpecs(t *testing.T) {
	raw := []byte(`{
		"type": "node.joined",
		"invite_id": "inv_abc123",
		"total_vcpus": 16,
		"total_mem_mb": 32768,
		"total_disk_mb": 204800,
		"node": {
			"id": "nod_xyz",
			"name": "gpu-node-01",
			"pool_id": "gpu",
			"arch": "amd64"
		},
		"runtimes": {
			"firecracker": {"kind": "firecracker", "available": true},
			"podman": {"kind": "podman", "available": true}
		}
	}`)

	ev, ok := parseNodeJoinedEvent(raw)
	if !ok || ev == nil {
		t.Fatalf("expected parseNodeJoinedEvent to succeed")
	}
	if ev.InviteID != "inv_abc123" {
		t.Fatalf("InviteID = %q, want inv_abc123", ev.InviteID)
	}
	if ev.effectiveID() != "nod_xyz" || ev.Name != "gpu-node-01" || ev.effectivePool() != "gpu" {
		t.Fatalf("unexpected identity: %+v", ev)
	}
	if ev.effectiveCPU() != 16 || ev.effectiveMemMB() != 32768 || ev.effectiveDiskMB() != 204800 {
		t.Fatalf("unexpected hardware specs: cpu=%d mem=%d disk=%d", ev.effectiveCPU(), ev.effectiveMemMB(), ev.effectiveDiskMB())
	}
	if got := ev.detectedRuntimes(); got != "fc,podman" {
		t.Fatalf("detectedRuntimes = %q, want fc,podman", got)
	}
}

func TestNodeJoinedMatchesInvite_ExactInviteID(t *testing.T) {
	ev := &nodeJoinedEvent{
		InviteID: "inv_target",
		ID:       "nod_1",
		Name:     "worker-a",
		PoolID:   "default",
	}

	if !nodeJoinedMatchesInvite(ev, "inv_target", "", "default") {
		t.Fatal("expected exact invite_id match to return true")
	}
	// Must NOT fall through to pool/name match when invite_id explicitly differs.
	if nodeJoinedMatchesInvite(ev, "inv_other", "worker-a", "default") {
		t.Fatal("expected mismatched invite_id to return false even when name and pool match")
	}
	// Legacy event without invite_id still matches by name/pool.
	legacyEv := &nodeJoinedEvent{ID: "nod_2", Name: "worker-a", PoolID: "default"}
	if !nodeJoinedMatchesInvite(legacyEv, "inv_target", "worker-a", "default") {
		t.Fatal("expected legacy event without invite_id to match by name")
	}
}
