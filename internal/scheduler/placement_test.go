package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

func TestSelectNodeForSandbox_Strategies(t *testing.T) {
	ctx := context.Background()
	nodes := []*db.WorkerNode{
		{
			ID:             "wrk-light",
			Name:           "light",
			PoolID:         "default",
			Status:         "ready",
			AllocatedVCPUs: 16,
			AllocatedMemMB: 16384,
			UsedVCPUs:      2,
			UsedMemMB:      2048,
			RunningVMs:     1,
		},
		{
			ID:             "wrk-busy",
			Name:           "busy",
			PoolID:         "default",
			Status:         "ready",
			AllocatedVCPUs: 16,
			AllocatedMemMB: 16384,
			UsedVCPUs:      10,
			UsedMemMB:      10240,
			RunningVMs:     4,
		},
		{
			ID:             "wrk-empty",
			Name:           "empty",
			PoolID:         "default",
			Status:         "ready",
			AllocatedVCPUs: 16,
			AllocatedMemMB: 16384,
			UsedVCPUs:      0,
			UsedMemMB:      0,
			RunningVMs:     0,
		},
	}

	req := SandboxPlacementRequest{VCPUs: 2, MemoryMB: 1024, DiskMB: 1024}

	t.Run("least_loaded", func(t *testing.T) {
		p := db.DefaultSchedulingPolicy()
		p.Strategy = "least_loaded"
		chosen, err := SelectNodeForSandbox(ctx, nodes, nil, req, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-empty" {
			t.Fatalf("expected wrk-empty for least_loaded, got %s", chosen.ID)
		}
	})

	t.Run("bin_pack", func(t *testing.T) {
		p := db.DefaultSchedulingPolicy()
		p.Strategy = "bin_pack"
		chosen, err := SelectNodeForSandbox(ctx, nodes, nil, req, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-busy" {
			t.Fatalf("expected wrk-busy for bin_pack, got %s", chosen.ID)
		}
	})

	t.Run("spread", func(t *testing.T) {
		p := db.DefaultSchedulingPolicy()
		p.Strategy = "spread"
		spreadNodes := []*db.WorkerNode{
			{ID: "wrk-a", PoolID: "default", Status: "ready", AllocatedVCPUs: 8, AllocatedMemMB: 8192, RunningVMs: 3, UsedMemMB: 1024},
			{ID: "wrk-b", PoolID: "default", Status: "ready", AllocatedVCPUs: 8, AllocatedMemMB: 8192, RunningVMs: 1, UsedMemMB: 4096},
			{ID: "wrk-c", PoolID: "default", Status: "ready", AllocatedVCPUs: 8, AllocatedMemMB: 8192, RunningVMs: 1, UsedMemMB: 512},
		}
		chosen, err := SelectNodeForSandbox(ctx, spreadNodes, nil, req, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-c" {
			t.Fatalf("expected wrk-c (lowest RunningVMs, lowest UsedMemMB) for spread, got %s", chosen.ID)
		}
	})

	t.Run("round_robin", func(t *testing.T) {
		p := db.DefaultSchedulingPolicy()
		p.Strategy = "round_robin"
		rrNodes := []*db.WorkerNode{
			{ID: "wrk-1", PoolID: "default", Status: "ready", AllocatedVCPUs: 8, AllocatedMemMB: 8192},
			{ID: "wrk-2", PoolID: "default", Status: "ready", AllocatedVCPUs: 8, AllocatedMemMB: 8192},
			{ID: "wrk-3", PoolID: "default", Status: "ready", AllocatedVCPUs: 8, AllocatedMemMB: 8192},
		}
		seen := make(map[string]bool)
		for i := 0; i < 3; i++ {
			chosen, err := SelectNodeForSandbox(ctx, rrNodes, nil, req, p)
			if err != nil {
				t.Fatalf("round_robin %d error: %v", i, err)
			}
			seen[chosen.ID] = true
		}
		if len(seen) != 3 {
			t.Fatalf("expected round_robin to cycle across all 3 nodes, saw %v", seen)
		}
	})
}

func TestSelectNodeForSandbox_ConstraintsAndExclusion(t *testing.T) {
	ctx := context.Background()
	p := db.DefaultSchedulingPolicy()

	local := &db.WorkerNode{
		ID:             "nod_host_local",
		Name:           "local",
		PoolID:         "default",
		Status:         "cordoned",
		AllocatedVCPUs: 8,
		AllocatedMemMB: 8192,
	}
	workers := []*db.WorkerNode{
		{
			ID:             "wrk-drain",
			Name:           "drain-node",
			PoolID:         "gpu",
			Status:         "draining",
			AllocatedVCPUs: 16,
			AllocatedMemMB: 32768,
		},
		{
			ID:             "wrk-off",
			Name:           "off-node",
			PoolID:         "gpu",
			Status:         "offline",
			AllocatedVCPUs: 16,
			AllocatedMemMB: 32768,
		},
		{
			ID:             "wrk-default",
			Name:           "default-node",
			PoolID:         "default",
			Status:         "ready",
			AllocatedVCPUs: 8,
			AllocatedMemMB: 16384,
		},
		{
			ID:             "wrk-gpu",
			Name:           "gpu-node",
			PoolID:         "gpu",
			Status:         "ready",
			AllocatedVCPUs: 8,
			AllocatedMemMB: 16384,
			LabelsJSON:     `{"tier":"gpu","zone":"eu-1"}`,
		},
	}

	req := SandboxPlacementRequest{VCPUs: 1, MemoryMB: 512, DiskMB: 1024}

	// Automatic placement skips cordoned, draining, offline, and dedicated custom-pool nodes
	chosen, err := SelectNodeForSandbox(ctx, workers, local, req, p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if chosen.ID != "wrk-default" {
		t.Fatalf("expected wrk-default, got %s", chosen.ID)
	}

	// Explicit pool constraint succeeds for gpu, fails for missing pool
	reqPool := req
	reqPool.PoolID = "gpu"
	chosen, err = SelectNodeForSandbox(ctx, workers, local, reqPool, p)
	if err != nil || chosen.ID != "wrk-gpu" {
		t.Fatalf("expected pool=gpu -> wrk-gpu, got chosen=%+v err=%v", chosen, err)
	}

	reqMissingPool := req
	reqMissingPool.PoolID = "nonexistent"
	if _, err := SelectNodeForSandbox(ctx, workers, local, reqMissingPool, p); err == nil {
		t.Fatalf("expected error for missing pool")
	}

	// Explicit WorkerID rejects cordoned/draining/offline/missing
	for _, badID := range []string{"nod_host_local", "wrk-drain", "wrk-off", "missing"} {
		badReq := req
		badReq.WorkerID = badID
		if _, err := SelectNodeForSandbox(ctx, workers, local, badReq, p); err == nil {
			t.Fatalf("expected error selecting unavailable worker %s", badID)
		}
	}

	// Explicit WorkerID + mismatched PoolID fails
	mismatchReq := req
	mismatchReq.WorkerID = "wrk-gpu"
	mismatchReq.PoolID = "default"
	if _, err := SelectNodeForSandbox(ctx, workers, local, mismatchReq, p); err == nil {
		t.Fatalf("expected error when worker pool mismatches requested pool")
	}

	// Label filtering
	lblReq := req
	lblReq.PoolID = "gpu"
	lblReq.Labels = map[string]string{"tier": "gpu"}
	chosen, err = SelectNodeForSandbox(ctx, workers, local, lblReq, p)
	if err != nil || chosen.ID != "wrk-gpu" {
		t.Fatalf("expected label match wrk-gpu, got %+v err=%v", chosen, err)
	}
	lblReq.Labels = map[string]string{"tier": "tpu"}
	if _, err := SelectNodeForSandbox(ctx, workers, local, lblReq, p); err == nil {
		t.Fatalf("expected error when no node matches labels")
	}
}

func TestSelectNodeForSandbox_ResourceLimits(t *testing.T) {
	ctx := context.Background()
	p := db.DefaultSchedulingPolicy()
	p.CPUHardOvercommitRatio = 2.0
	p.HostReservedDiskMB = 2048

	assertLimitErr := func(t *testing.T, err error, wantResource string) {
		t.Helper()
		var rle *api.ResourceLimitError
		if !errors.As(err, &rle) {
			t.Fatalf("expected *api.ResourceLimitError (%s), got %T: %v", wantResource, err, err)
		}
		if rle.Resource != wantResource || rle.LimitType != "hard" {
			t.Fatalf("unexpected ResourceLimitError: %+v", rle)
		}
	}

	t.Run("disk_allocated_hard_limit", func(t *testing.T) {
		n := &db.WorkerNode{
			ID:              "w-disk",
			Status:          "ready",
			AllocatedVCPUs:  8,
			AllocatedMemMB:  8192,
			AllocatedDiskMB: 10000,
			UsedDiskMB:      8000,
			AvailableDiskMB: 50000,
		}
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 512, DiskMB: 3000,
		}, p)
		assertLimitErr(t, err, "disk")
	})

	t.Run("disk_host_reserve_limit", func(t *testing.T) {
		n := &db.WorkerNode{
			ID:              "w-reserve",
			Status:          "ready",
			AllocatedVCPUs:  8,
			AllocatedMemMB:  8192,
			AllocatedDiskMB: 100000,
			AvailableDiskMB: 1024, // below HostReservedDiskMB=2048
		}
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		assertLimitErr(t, err, "disk")
	})

	t.Run("disk_allocated_zero_uses_total_and_physical_and_available", func(t *testing.T) {
		// 1. AllocatedDiskMB=0 falls back to TotalDiskMB
		nTotal := &db.WorkerNode{
			ID:              "w-disk-total",
			Status:          "ready",
			AllocatedVCPUs:  8,
			AllocatedMemMB:  8192,
			AllocatedDiskMB: 0,
			TotalDiskMB:     10000,
			UsedDiskMB:      8500,
		}
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{nTotal}, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 512, DiskMB: 2048,
		}, p)
		assertLimitErr(t, err, "disk")

		// 2. AllocatedDiskMB=0 and TotalDiskMB=0 falls back to PhysicalDiskMB - HostReservedDiskMB
		nPhys := &db.WorkerNode{
			ID:              "w-disk-phys",
			Status:          "ready",
			AllocatedVCPUs:  8,
			AllocatedMemMB:  8192,
			AllocatedDiskMB: 0,
			TotalDiskMB:     0,
			PhysicalDiskMB:  8192, // effective = 8192 - 2048 = 6144
			UsedDiskMB:      5000,
		}
		_, err = SelectNodeForSandbox(ctx, []*db.WorkerNode{nPhys}, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 512, DiskMB: 2048,
		}, p)
		assertLimitErr(t, err, "disk")

		// 3. AllocatedDiskMB=0, TotalDiskMB=0, PhysicalDiskMB=0 still enforces AvailableDiskMB
		nAvail := &db.WorkerNode{
			ID:              "w-disk-avail",
			Status:          "ready",
			AllocatedVCPUs:  8,
			AllocatedMemMB:  8192,
			AllocatedDiskMB: 0,
			AvailableDiskMB: 3000,
		}
		_, err = SelectNodeForSandbox(ctx, []*db.WorkerNode{nAvail}, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 512, DiskMB: 4096,
		}, p)
		assertLimitErr(t, err, "disk")
	})

	t.Run("memory_hard_limit", func(t *testing.T) {
		n := &db.WorkerNode{
			ID:             "w-mem",
			Status:         "ready",
			AllocatedVCPUs: 8,
			AllocatedMemMB: 4096,
			UsedMemMB:      3500,
		}
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 1024, DiskMB: 1024,
		}, p)
		assertLimitErr(t, err, "memory")
	})

	t.Run("cpu_overcommit_allowed_then_hard_limit", func(t *testing.T) {
		n := &db.WorkerNode{
			ID:             "w-cpu",
			Status:         "ready",
			AllocatedVCPUs: 4, // hard limit = 4 * 2.0 = 8
			AllocatedMemMB: 16384,
			UsedVCPUs:      6,
		}
		// 6 + 2 = 8 <= 8 -> allowed
		chosen, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 2, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err != nil || chosen.ID != "w-cpu" {
			t.Fatalf("expected CPU overcommit within 2x ratio to succeed, got %+v err=%v", chosen, err)
		}
		// 6 + 3 = 9 > 8 -> hard CPU limit error
		_, err = SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 3, MemoryMB: 512, DiskMB: 1024,
		}, p)
		assertLimitErr(t, err, "cpu")
	})

	t.Run("cpu_check_skipped_for_stopped_create", func(t *testing.T) {
		n := &db.WorkerNode{
			ID:             "w-cpu-skip",
			Status:         "ready",
			AllocatedVCPUs: 2,
			AllocatedMemMB: 16384,
		}
		// A stopped sandbox reserves RAM/disk but not CPU until it runs.
		chosen, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 8, MemoryMB: 512, DiskMB: 1024, SkipCPUCheck: true,
		}, p)
		if err != nil || chosen.ID != "w-cpu-skip" {
			t.Fatalf("expected skipped CPU check to allow oversized stopped sandbox, got %+v err=%v", chosen, err)
		}
	})

	t.Run("configured_capacity_wins_over_physical", func(t *testing.T) {
		n := &db.WorkerNode{
			ID:              "w-configured",
			Status:          "ready",
			AllocatedVCPUs:  8,
			AllocatedMemMB:  65536,
			AllocatedDiskMB: 100000,
			PhysicalVCPUs:   2,
			PhysicalMemMB:   8192,
			PhysicalDiskMB:  8192,
			AvailableMemMB:  4096,
			AvailableDiskMB: 4096,
		}
		// Explicit capacity is the admin-declared ceiling (clamped to physical
		// capacity at startup/registration), so it must not be re-clamped here.
		chosen, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{n}, nil, SandboxPlacementRequest{
			VCPUs: 4, MemoryMB: 16384, DiskMB: 50000,
		}, p)
		if err != nil || chosen.ID != "w-configured" {
			t.Fatalf("expected configured capacity to be authoritative, got %+v err=%v", chosen, err)
		}
	})
}

type policyMockStore struct {
	*mockStore
	policy db.ClusterSchedulingPolicy
}

func (p *policyMockStore) GetSchedulingPolicy(ctx context.Context) (db.ClusterSchedulingPolicy, error) {
	return p.policy, nil
}

func (p *policyMockStore) ListWorkerNodes(ctx context.Context) ([]*db.WorkerNode, error) {
	out := make([]*db.WorkerNode, 0, len(p.nodes))
	for _, n := range p.nodes {
		out = append(out, n)
	}
	return out, nil
}

func TestSchedulerScheduleNext_PolicyAndExclusion(t *testing.T) {
	reg := NewWorkerRegistry()
	base := newMockStore()
	policy := db.DefaultSchedulingPolicy()
	policy.Strategy = "bin_pack"
	policy.CPUHardOvercommitRatio = 2.0
	store := &policyMockStore{mockStore: base, policy: policy}
	sched := NewScheduler(reg, store)

	// Register 3 workers with nil conn just to inspect selection? Send requires conn, so we verify eligibility filtering cleanly:
	// Put a cordoned node in DB and ready nodes in DB; ScheduleNext excludes cordoned even if Worker.Status == "ready".
	store.nodes["w-cordoned"] = &db.WorkerNode{
		ID:             "w-cordoned",
		PoolID:         "default",
		Status:         "cordoned",
		AllocatedVCPUs: 16,
		AllocatedMemMB: 16384,
	}
	store.nodes["w-pack"] = &db.WorkerNode{
		ID:             "w-pack",
		PoolID:         "default",
		Status:         "ready",
		AllocatedVCPUs: 4, // hard limit = 8 with 2x ratio
		AllocatedMemMB: 8192,
		UsedVCPUs:      3,
		UsedMemMB:      4096,
	}
	store.nodes["w-empty"] = &db.WorkerNode{
		ID:             "w-empty",
		PoolID:         "default",
		Status:         "ready",
		AllocatedVCPUs: 8,
		AllocatedMemMB: 16384,
		UsedVCPUs:      0,
		UsedMemMB:      0,
	}

	// Verify buildWorkerNodeView + orderNodesByStrategy directly mirrors ScheduleNext ranking
	wCordoned := &Worker{ID: "w-cordoned", PoolID: "default", Status: "ready", Capabilities: map[string]interface{}{"architecture": "amd64"}}
	wPack := &Worker{ID: "w-pack", PoolID: "default", Status: "ready", Capabilities: map[string]interface{}{"architecture": "amd64"}}
	wEmpty := &Worker{ID: "w-empty", PoolID: "default", Status: "ready", Capabilities: map[string]interface{}{"architecture": "amd64"}}

	nvCordoned := buildWorkerNodeView(wCordoned, store.nodes["w-cordoned"])
	if nvCordoned.Status != "cordoned" {
		t.Fatalf("expected cordoned DB status preserved, got %q", nvCordoned.Status)
	}
	nvPack := buildWorkerNodeView(wPack, store.nodes["w-pack"])
	nvEmpty := buildWorkerNodeView(wEmpty, store.nodes["w-empty"])

	// Job requests 3 vCPUs (exceeds w-pack physical 4-3=1, but fits 2x overcommit 3+3=6 <= 8)
	placeReq := SandboxPlacementRequest{VCPUs: 3, MemoryMB: 1024}
	if err := checkNodeFits(nvPack, placeReq, policy); err != nil {
		t.Fatalf("expected w-pack to fit with 2x CPU overcommit, got %v", err)
	}
	ordered := orderNodesByStrategy([]*db.WorkerNode{nvEmpty, nvPack}, policy)
	if len(ordered) != 2 || ordered[0].ID != "w-pack" {
		t.Fatalf("expected bin_pack to rank w-pack first, got %+v", ordered)
	}

	// Ensure ScheduleNext with only cordoned worker in registry falls back to local instead of assigning cordoned worker
	_ = reg.workers
	reg.mu.Lock()
	reg.workers["w-cordoned"] = wCordoned
	reg.mu.Unlock()
	local := &mockLocalExecutor{}
	sched.SetLocalExecutor(local)
	specJSON, _ := json.Marshal(api.JobSpec{Architecture: "amd64", VCPUs: 1, MemoryMB: 512, Command: []string{"echo", "ok"}})
	store.jobs = append(store.jobs, &db.Job{
		ID:       "job-cordoned-skip",
		Type:     "command",
		State:    "queued",
		SpecJSON: string(specJSON),
		QueuedAt: time.Now().UTC(),
	})
	assigned, err := sched.ScheduleNext(context.Background())
	if err != nil {
		t.Fatalf("ScheduleNext error: %v", err)
	}
	if assigned != 0 {
		t.Fatalf("expected cordoned worker not to be assigned job, got assigned=%d", assigned)
	}
	if len(store.attempts) != 0 {
		t.Fatalf("expected 0 attempts on cordoned worker, got %d", len(store.attempts))
	}
}

func TestSelectNodeForSandbox_RuntimeAndProtocolFiltering(t *testing.T) {
	ctx := context.Background()
	p := db.DefaultSchedulingPolicy()

	mustJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	v1LegacyNode := &db.WorkerNode{
		ID:               "wrk-v1-legacy",
		Name:             "legacy-fc",
		PoolID:           "default",
		Status:           "ready",
		AllocatedVCPUs:   16,
		AllocatedMemMB:   32768,
		AllocatedDiskMB:  200000,
		CapabilitiesJSON: mustJSON(map[string]any{"virtualization": true, "firecracker": true}),
	}
	v1NoFCNode := &db.WorkerNode{
		ID:               "wrk-v1-nofc",
		Name:             "legacy-nofc",
		PoolID:           "default",
		Status:           "ready",
		AllocatedVCPUs:   16,
		AllocatedMemMB:   32768,
		AllocatedDiskMB:  200000,
		CapabilitiesJSON: mustJSON(map[string]any{"virtualization": false}),
	}
	v2QEMUNode := &db.WorkerNode{
		ID:              "wrk-v2-qemu",
		Name:            "qemu-node",
		PoolID:          "default",
		Status:          "ready",
		AllocatedVCPUs:  16,
		AllocatedMemMB:  32768,
		AllocatedDiskMB: 200000,
		CapabilitiesJSON: mustJSON(map[string]any{
			"protocol_version": 2,
			"runtimes": map[string]api.RuntimeCapability{
				"firecracker": {Kind: "firecracker", Available: false, ReasonUnavailable: "/dev/kvm unavailable"},
				"qemu":        {Kind: "qemu", Available: true, RequiresKVM: true},
				"podman":      {Kind: "podman", Available: false, ReasonUnavailable: "podman not found"},
			},
		}),
	}
	v2PodmanNode := &db.WorkerNode{
		ID:              "wrk-v2-podman",
		Name:            "podman-node",
		PoolID:          "default",
		Status:          "ready",
		AllocatedVCPUs:  8,
		AllocatedMemMB:  16384,
		AllocatedDiskMB: 100000,
		CapabilitiesJSON: mustJSON(map[string]any{
			"runtimes": map[string]api.RuntimeCapability{
				"podman": {Kind: "podman", Available: true},
			},
		}),
	}

	nodes := []*db.WorkerNode{v1LegacyNode, v1NoFCNode, v2QEMUNode, v2PodmanNode}

	t.Run("default_runtime_selects_firecracker_legacy_v1", func(t *testing.T) {
		chosen, err := SelectNodeForSandbox(ctx, nodes, nil, SandboxPlacementRequest{
			VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-v1-legacy" {
			t.Fatalf("expected wrk-v1-legacy, got %s", chosen.ID)
		}
	})

	t.Run("explicit_qemu_selects_v2_qemu_node", func(t *testing.T) {
		chosen, err := SelectNodeForSandbox(ctx, nodes, nil, SandboxPlacementRequest{
			Runtime: "qemu", VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-v2-qemu" {
			t.Fatalf("expected wrk-v2-qemu, got %s", chosen.ID)
		}
	})

	t.Run("explicit_podman_selects_v2_node_without_explicit_protocol_version", func(t *testing.T) {
		chosen, err := SelectNodeForSandbox(ctx, nodes, nil, SandboxPlacementRequest{
			Runtime: "podman", VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-v2-podman" {
			t.Fatalf("expected wrk-v2-podman, got %s", chosen.ID)
		}
	})

	t.Run("v1_worker_rejected_for_qemu_podman_and_require_v2", func(t *testing.T) {
		for _, req := range []SandboxPlacementRequest{
			{WorkerID: "wrk-v1-legacy", Runtime: "qemu", VCPUs: 1, MemoryMB: 512, DiskMB: 1024},
			{WorkerID: "wrk-v1-legacy", Runtime: "podman", VCPUs: 1, MemoryMB: 512, DiskMB: 1024},
			{WorkerID: "wrk-v1-legacy", Runtime: "firecracker", RequireProtocolVersion: 2, VCPUs: 1, MemoryMB: 512, DiskMB: 1024},
		} {
			_, err := SelectNodeForSandbox(ctx, nodes, nil, req, p)
			if err == nil {
				t.Fatalf("expected error for v1 worker with request %+v", req)
			}
			if !strings.Contains(err.Error(), "protocol v1") && !strings.Contains(err.Error(), "protocol v2") {
				t.Fatalf("expected protocol version explanation, got: %v", err)
			}
		}
	})

	t.Run("explicit_worker_missing_runtime_includes_reason", func(t *testing.T) {
		_, err := SelectNodeForSandbox(ctx, nodes, nil, SandboxPlacementRequest{
			WorkerID: "wrk-v2-qemu", Runtime: "firecracker", VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "/dev/kvm unavailable") {
			t.Fatalf("expected actionable unavailable reason, got: %v", err)
		}
	})

	t.Run("missing_runtime_error_lists_available_runtimes_not_capacity", func(t *testing.T) {
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{v1LegacyNode, v2PodmanNode}, nil, SandboxPlacementRequest{
			Runtime: "qemu", VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err == nil {
			t.Fatal("expected error when no node supports qemu")
		}
		var rle *api.ResourceLimitError
		if errors.As(err, &rle) {
			t.Fatalf("expected missing-runtime error, not ResourceLimitError: %v", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, `runtime "qemu"`) || !strings.Contains(msg, "firecracker") || !strings.Contains(msg, "podman") {
			t.Fatalf("expected error to name requested and available runtimes, got: %q", msg)
		}
	})

	t.Run("capacity_error_distinguished_when_runtime_supported", func(t *testing.T) {
		tinyPodman := *v2PodmanNode
		tinyPodman.ID = "wrk-v2-podman-tiny"
		tinyPodman.AllocatedMemMB = 256
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{v1LegacyNode, &tinyPodman}, nil, SandboxPlacementRequest{
			Runtime: "podman", VCPUs: 1, MemoryMB: 1024, DiskMB: 512,
		}, p)
		var rle *api.ResourceLimitError
		if !errors.As(err, &rle) || rle.Resource != "memory" {
			t.Fatalf("expected memory ResourceLimitError when podman node lacks RAM, got %T: %v", err, err)
		}
	})

	t.Run("require_protocol_v2_filters_out_v1_firecracker", func(t *testing.T) {
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{v1LegacyNode}, nil, SandboxPlacementRequest{
			Runtime: "firecracker", RequireProtocolVersion: 2, VCPUs: 1, MemoryMB: 512, DiskMB: 1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "protocol v2") || !strings.Contains(err.Error(), "firecracker") {
			t.Fatalf("expected protocol v2 error listing available firecracker runtime, got: %v", err)
		}
	})

	t.Run("legacy_v1_firecracker_false_rejected", func(t *testing.T) {
		fcFalse := &db.WorkerNode{
			ID:               "wrk-v1-fcfalse",
			Status:           "ready",
			AllocatedVCPUs:   8,
			AllocatedMemMB:   8192,
			CapabilitiesJSON: mustJSON(map[string]any{"firecracker": false, "virtualization": true}),
		}
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{fcFalse}, nil, SandboxPlacementRequest{
			Runtime: "firecracker", VCPUs: 1, MemoryMB: 512,
		}, p)
		if err == nil || !strings.Contains(err.Error(), `runtime "firecracker"`) {
			t.Fatalf("expected firecracker=false rejection, got: %v", err)
		}
	})
}

func TestSelectNodeForSandbox_NetworkLocality(t *testing.T) {
	ctx := context.Background()
	p := db.DefaultSchedulingPolicy()
	p.Strategy = "least_loaded"

	mustJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	v1Caps := mustJSON(map[string]any{
		"virtualization": true,
		"firecracker":    true,
	})
	v2BasicCaps := mustJSON(map[string]any{
		"protocol_version": 2,
		"features":         []string{"multi_runtime", "virtual_networks", "node_dns"},
		"runtimes": map[string]api.RuntimeCapability{
			"firecracker": {Kind: "firecracker", Available: true},
		},
	})
	v2WGCaps := mustJSON(map[string]any{
		"protocol_version": 2,
		"features":         []string{"multi_runtime", "virtual_networks", "node_dns", "wg_mesh"},
		"runtimes": map[string]api.RuntimeCapability{
			"firecracker": {Kind: "firecracker", Available: true},
		},
	})

	newNode := func(id, name, status, caps string, usedMem int) *db.WorkerNode {
		return &db.WorkerNode{
			ID:               id,
			Name:             name,
			PoolID:           "default",
			Status:           status,
			AllocatedVCPUs:   16,
			AllocatedMemMB:   8192,
			AllocatedDiskMB:  100000,
			UsedMemMB:        usedMem,
			CapabilitiesJSON: caps,
		}
	}

	t.Run("v1_worker_rejected_for_named_network", func(t *testing.T) {
		v1Node := newNode("wrk-v1", "v1", "ready", v1Caps, 0)
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{v1Node}, nil, SandboxPlacementRequest{
			NetworkID: "net-app",
			VCPUs:     1,
			MemoryMB:  512,
			DiskMB:    1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "protocol v2") || !strings.Contains(err.Error(), "net-app") {
			t.Fatalf("expected protocol v2 rejection naming network, got: %v", err)
		}

		// Explicit v1 worker is also rejected for named network.
		_, err = SelectNodeForSandbox(ctx, []*db.WorkerNode{v1Node}, nil, SandboxPlacementRequest{
			WorkerID:  "wrk-v1",
			NetworkID: "net-app",
			VCPUs:     1,
			MemoryMB:  512,
			DiskMB:    1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "protocol v2") || !strings.Contains(err.Error(), "net-app") {
			t.Fatalf("expected explicit v1 worker protocol v2 rejection, got: %v", err)
		}
	})

	t.Run("step3a_strict_pinning_success_and_matching_worker", func(t *testing.T) {
		pinned := newNode("wrk-pin", "pin-node", "ready", v2BasicCaps, 4096)
		empty := newNode("wrk-empty", "empty-node", "ready", v2WGCaps, 0)
		nodes := []*db.WorkerNode{empty, pinned}

		chosen, err := SelectNodeForSandbox(ctx, nodes, nil, SandboxPlacementRequest{
			NetworkID:           "net-app",
			NetworkPinnedNodeID: "wrk-pin",
			VCPUs:               1,
			MemoryMB:            512,
			DiskMB:              1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-pin" {
			t.Fatalf("expected strict pin to wrk-pin despite wrk-empty having more headroom, got %s", chosen.ID)
		}

		// Matching explicit WorkerID by ID and by Name succeeds.
		for _, wID := range []string{"wrk-pin", "pin-node"} {
			chosen, err = SelectNodeForSandbox(ctx, nodes, nil, SandboxPlacementRequest{
				WorkerID:            wID,
				NetworkID:           "net-app",
				NetworkPinnedNodeID: "wrk-pin",
				VCPUs:               1,
				MemoryMB:            512,
				DiskMB:              1024,
			}, p)
			if err != nil || chosen.ID != "wrk-pin" {
				t.Fatalf("expected WorkerID=%q matching pinned node to succeed, got %+v err=%v", wID, chosen, err)
			}
		}
	})

	t.Run("step3a_strict_pinning_conflicting_explicit_worker_error", func(t *testing.T) {
		pinned := newNode("wrk-pin", "pin-node", "ready", v2BasicCaps, 0)
		other := newNode("wrk-other", "other-node", "ready", v2BasicCaps, 0)
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{pinned, other}, nil, SandboxPlacementRequest{
			WorkerID:            "wrk-other",
			NetworkID:           "net-app",
			NetworkPinnedNodeID: "wrk-pin",
			VCPUs:               1,
			MemoryMB:            512,
			DiskMB:              1024,
		}, p)
		if err == nil {
			t.Fatal("expected error for conflicting explicit WorkerID")
		}
		msg := err.Error()
		if !strings.Contains(msg, "net-app") || !strings.Contains(msg, "wrk-pin") || !strings.Contains(msg, "wrk-other") || !strings.Contains(msg, "L2/L3 locality") {
			t.Fatalf("expected actionable locality conflict error, got: %q", msg)
		}
	})

	t.Run("step3a_strict_pinning_missing_and_offline_node_errors", func(t *testing.T) {
		other := newNode("wrk-other", "other-node", "ready", v2WGCaps, 0)
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{other}, nil, SandboxPlacementRequest{
			NetworkID:           "net-app",
			NetworkPinnedNodeID: "wrk-gone",
			VCPUs:               1,
			MemoryMB:            512,
			DiskMB:              1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "net-app") || !strings.Contains(err.Error(), "wrk-gone") || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected actionable missing pinned node error, got: %v", err)
		}

		offline := newNode("wrk-off", "off-node", "offline", v2WGCaps, 0)
		_, err = SelectNodeForSandbox(ctx, []*db.WorkerNode{offline, other}, nil, SandboxPlacementRequest{
			NetworkID:           "net-app",
			NetworkPinnedNodeID: "wrk-off",
			VCPUs:               1,
			MemoryMB:            512,
			DiskMB:              1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "net-app") || !strings.Contains(err.Error(), "wrk-off") || !strings.Contains(err.Error(), "offline") {
			t.Fatalf("expected actionable offline pinned node error, got: %v", err)
		}
	})

	t.Run("step3a_strict_pinning_capacity_error_wraps_resource_limit", func(t *testing.T) {
		full := newNode("wrk-full", "full-node", "ready", v2BasicCaps, 7900)
		empty := newNode("wrk-empty", "empty-node", "ready", v2WGCaps, 0)
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{full, empty}, nil, SandboxPlacementRequest{
			NetworkID:           "net-app",
			NetworkPinnedNodeID: "wrk-full",
			VCPUs:               1,
			MemoryMB:            1024,
			DiskMB:              1024,
		}, p)
		if err == nil {
			t.Fatal("expected capacity error when pinned node is full")
		}
		var rle *api.ResourceLimitError
		if !errors.As(err, &rle) || rle.Resource != "memory" || rle.NodeID != "wrk-full" {
			t.Fatalf("expected wrapped memory ResourceLimitError for wrk-full, got %T: %v", err, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "net-app") || !strings.Contains(msg, "wrk-full") || !strings.Contains(msg, "L2/L3 locality") {
			t.Fatalf("expected error to mention network pin and locality, got: %q", msg)
		}
	})

	t.Run("step3a_strict_pinning_rejects_v1_pinned_node", func(t *testing.T) {
		pinnedV1 := newNode("wrk-pin-v1", "pin-v1", "ready", v1Caps, 0)
		_, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{pinnedV1}, nil, SandboxPlacementRequest{
			NetworkID:           "net-app",
			NetworkPinnedNodeID: "wrk-pin-v1",
			VCPUs:               1,
			MemoryMB:            512,
			DiskMB:              1024,
		}, p)
		if err == nil || !strings.Contains(err.Error(), "protocol v2") || !strings.Contains(err.Error(), "net-app") || !strings.Contains(err.Error(), "wrk-pin-v1") {
			t.Fatalf("expected protocol v2 rejection for v1 pinned node, got: %v", err)
		}
	})

	t.Run("step3b_multi_node_prefers_pinned_node_when_it_fits", func(t *testing.T) {
		pinned := newNode("wrk-pin", "pin-node", "ready", v2BasicCaps, 4096)
		wgEmpty := newNode("wrk-wg", "wg-node", "ready", v2WGCaps, 0)
		chosen, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{wgEmpty, pinned}, nil, SandboxPlacementRequest{
			NetworkID:             "net-mesh",
			NetworkPinnedNodeID:   "wrk-pin",
			AllowMultiNodeNetwork: true,
			VCPUs:                 1,
			MemoryMB:              512,
			DiskMB:                1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-pin" {
			t.Fatalf("expected Step 3B to prefer pinned node wrk-pin when it fits, got %s", chosen.ID)
		}
	})

	t.Run("step3b_multi_node_fallback_prefers_wg_mesh_when_pinned_full", func(t *testing.T) {
		pinnedFull := newNode("wrk-pin-full", "pin-full", "ready", v2WGCaps, 7900)
		v1Empty := newNode("wrk-v1", "v1-node", "ready", v1Caps, 0)
		v2BasicEmpty := newNode("wrk-v2-basic", "v2-basic", "ready", v2BasicCaps, 0)
		v2WGBusy := newNode("wrk-v2-wg", "v2-wg", "ready", v2WGCaps, 4096)

		chosen, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{pinnedFull, v1Empty, v2BasicEmpty, v2WGBusy}, nil, SandboxPlacementRequest{
			NetworkID:             "net-mesh",
			NetworkPinnedNodeID:   "wrk-pin-full",
			AllowMultiNodeNetwork: true,
			VCPUs:                 1,
			MemoryMB:              1024,
			DiskMB:                1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-v2-wg" {
			t.Fatalf("expected Step 3B fallback to prefer WG-capable v2 node wrk-v2-wg over non-WG wrk-v2-basic and v1 wrk-v1, got %s", chosen.ID)
		}
	})

	t.Run("step3b_multi_node_fallback_to_plain_v2_when_no_wg_mesh", func(t *testing.T) {
		pinnedOffline := newNode("wrk-pin-off", "pin-off", "offline", v2WGCaps, 0)
		v1Empty := newNode("wrk-v1", "v1-node", "ready", v1Caps, 0)
		v2Basic := newNode("wrk-v2-basic", "v2-basic", "ready", v2BasicCaps, 1024)

		chosen, err := SelectNodeForSandbox(ctx, []*db.WorkerNode{pinnedOffline, v1Empty, v2Basic}, nil, SandboxPlacementRequest{
			NetworkID:             "net-mesh",
			NetworkPinnedNodeID:   "wrk-pin-off",
			AllowMultiNodeNetwork: true,
			VCPUs:                 1,
			MemoryMB:              512,
			DiskMB:                1024,
		}, p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if chosen.ID != "wrk-v2-basic" {
			t.Fatalf("expected Step 3B fallback to select ready v2 node wrk-v2-basic, got %s", chosen.ID)
		}
	})
}
