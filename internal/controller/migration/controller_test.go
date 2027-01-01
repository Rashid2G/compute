package migration_test

import (
	"context"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/controller/migration"
	"github.com/Rashid2G/compute/internal/controller/reconcile"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestMigrationFullLifecycleWithSchedulerAndController(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Seed two Ready nodes supporting Podman.
	for _, id := range []string{"nod_src", "nod_dst"} {
		n := model.Node{
			ObjectMeta: model.ObjectMeta{ID: id, Name: id},
			Spec:       model.NodeSpec{PoolID: "default"},
			Status: model.NodeStatus{
				Phase: "Ready",
				Capacity: model.ResourceVector{
					MilliVCPU: 4000,
					MemoryMB:  8192,
					DiskMB:    50000,
				},
				Allocatable: model.ResourceVector{
					MilliVCPU: 4000,
					MemoryMB:  8192,
					DiskMB:    50000,
				},
				Runtimes: []model.RuntimeCapability{
					{Name: model.RuntimePodman, Available: true},
				},
			},
		}
		if err := st.Create(ctx, model.KindNode, &n); err != nil {
			t.Fatalf("create node %s: %v", id, err)
		}
	}

	now := time.Now().UTC()
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			ID:       "sbx_mig_full",
			Name:     "mig-box",
			TenantID: "ten_1",
		},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimePodman,
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024},
			},
		},
		Binding: &model.SandboxBinding{
			NodeID:  "nod_src",
			BoundAt: now,
			Epoch:   1,
		},
		Status: model.SandboxStatus{Phase: "Running"},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	ep := model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{
			ID:       "ep_mig_full",
			Name:     "mig-ep",
			TenantID: "ten_1",
		},
		Spec: model.NetworkEndpointSpec{
			SandboxID: sbx.ID,
			NetworkID: "net_1",
			NodeID:    "nod_src",
			IP:        "10.88.0.2",
			MAC:       "02:00:0a:58:00:02",
		},
	}
	if err := st.Create(ctx, model.KindNetworkEndpoint, &ep); err != nil {
		t.Fatalf("create endpoint: %v", err)
	}

	// Start Migration Controller BEFORE Scheduler so Migration immediately transitions
	// Pending -> Reserving (reproducing the exact race observed in GCP testing).
	var transferred bool
	var cleanedSource bool
	ctrl := migration.New(reconcile.Deps{Store: st}, migration.Options{
		TransferFunc: func(_ context.Context, mig *model.Migration, _ *model.Sandbox) (int64, error) {
			transferred = true
			return 0, nil
		},
		CleanupSourceFunc: func(_ context.Context, _ *model.Migration, _ *model.Sandbox) error {
			cleanedSource = true
			return nil
		},
	})
	go func() { _ = ctrl.Run(ctx) }()

	mig := model.Migration{
		ObjectMeta: model.ObjectMeta{
			ID:       "mig_e2e_1",
			Name:     "mig-1",
			TenantID: "ten_1",
		},
		Spec: model.MigrationSpec{
			SandboxID:    sbx.ID,
			TargetNodeID: "nod_dst",
		},
		Status: model.MigrationStatus{
			Phase: migration.PhasePending,
		},
	}
	if err := st.Create(ctx, model.KindMigration, &mig); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	// Wait for Migration Controller to advance Pending -> Reserving with empty TargetNodeID.
	waitUntil(t, 3*time.Second, "migration enters Reserving", func() bool {
		var cur model.Migration
		return st.Get(ctx, model.KindMigration, mig.ID, &cur) == nil && cur.Status.Phase == migration.PhaseReserving
	})

	// Now start Scheduler: it must pick up the Reserving migration with empty TargetNodeID,
	// reserve nod_dst, and allow the Migration Controller to drive it to Succeeded.
	sched := scheduler.New(st)
	go func() { _ = sched.Run(ctx) }()

	var finalMig model.Migration
	waitUntil(t, 5*time.Second, "migration reaches Succeeded", func() bool {
		return st.Get(ctx, model.KindMigration, mig.ID, &finalMig) == nil && finalMig.Status.Phase == migration.PhaseSucceeded
	})

	if finalMig.Status.SourceNodeID != "nod_src" || finalMig.Status.TargetNodeID != "nod_dst" {
		t.Fatalf("unexpected migration nodes: src=%q dst=%q", finalMig.Status.SourceNodeID, finalMig.Status.TargetNodeID)
	}
	if !transferred || !cleanedSource {
		t.Fatalf("expected transfer and cleanup to run: transferred=%v cleaned=%v", transferred, cleanedSource)
	}

	var updatedSbx model.Sandbox
	if err := st.Get(ctx, model.KindSandbox, sbx.ID, &updatedSbx); err != nil {
		t.Fatalf("get updated sandbox: %v", err)
	}
	if updatedSbx.Binding == nil || updatedSbx.Binding.NodeID != "nod_dst" || updatedSbx.Binding.Epoch != 2 {
		t.Fatalf("unexpected sandbox binding after migration: %+v", updatedSbx.Binding)
	}
	if updatedSbx.HasFinalizer(model.FinalizerMigrationSource) {
		t.Fatal("expected FinalizerMigrationSource to be removed after Succeeded")
	}

	var updatedEP model.NetworkEndpoint
	if err := st.Get(ctx, model.KindNetworkEndpoint, ep.ID, &updatedEP); err != nil {
		t.Fatalf("get updated endpoint: %v", err)
	}
	if updatedEP.Spec.NodeID != "nod_dst" {
		t.Fatalf("expected endpoint NodeID=nod_dst, got %q", updatedEP.Spec.NodeID)
	}
}
