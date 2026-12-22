package scheduler

import (
	"context"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
)

func TestQA03_PoolBoundariesAndRuntimeReady(t *testing.T) {
	policy := db.ClusterSchedulingPolicy{
		Strategy: "least_loaded",
	}

	localNode := &db.WorkerNode{
		ID:               "nod_host_local",
		PoolID:           "default",
		Status:           "ready",
		AllocatedVCPUs:   8,
		AllocatedMemMB:   8192,
		AllocatedDiskMB:  100000,
		CapabilitiesJSON: `{"runtime_ready":true}`,
	}
	customPoolWorker := &db.WorkerNode{
		ID:               "wrk-qa12",
		PoolID:           "qa12-pool",
		Status:           "ready",
		AllocatedVCPUs:   16,
		AllocatedMemMB:   16384,
		AllocatedDiskMB:  100000,
		CapabilitiesJSON: `{"runtime_ready":true}`,
	}
	unreadyDefaultWorker := &db.WorkerNode{
		ID:               "wrk-unready",
		PoolID:           "default",
		Status:           "ready",
		AllocatedVCPUs:   16,
		AllocatedMemMB:   16384,
		AllocatedDiskMB:  100000,
		CapabilitiesJSON: `{"runtime_ready":false,"runtime_error":"base rootfs image missing"}`,
	}

	// 1. Default-pool request MUST NOT spill into custom pool worker, and MUST skip unready worker
	chosen, err := SelectNodeForSandbox(
		context.Background(),
		[]*db.WorkerNode{customPoolWorker, unreadyDefaultWorker},
		localNode,
		SandboxPlacementRequest{VCPUs: 1, MemoryMB: 512, DiskMB: 1024},
		policy,
	)
	if err != nil {
		t.Fatalf("SelectNodeForSandbox failed: %v", err)
	}
	if chosen.ID != "nod_host_local" {
		t.Fatalf("expected nod_host_local, got %q (pool=%q)", chosen.ID, chosen.PoolID)
	}

	// 2. If only custom-pool worker exists and no default pool worker, default request must fail
	if _, err := SelectNodeForSandbox(
		context.Background(),
		[]*db.WorkerNode{customPoolWorker},
		nil,
		SandboxPlacementRequest{VCPUs: 1, MemoryMB: 512, DiskMB: 1024},
		policy,
	); err == nil {
		t.Fatalf("expected error when no default-pool workers exist")
	}

	// 3. Explicit pool request selects custom-pool worker
	chosenCustom, err := SelectNodeForSandbox(
		context.Background(),
		[]*db.WorkerNode{customPoolWorker},
		localNode,
		SandboxPlacementRequest{PoolID: "qa12-pool", VCPUs: 1, MemoryMB: 512, DiskMB: 1024},
		policy,
	)
	if err != nil {
		t.Fatalf("expected custom pool selection to succeed, got %v", err)
	}
	if chosenCustom.ID != "wrk-qa12" {
		t.Fatalf("expected wrk-qa12, got %q", chosenCustom.ID)
	}
}
