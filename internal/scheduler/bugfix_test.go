package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestLedgerMigrationReservingWithoutClaimNotDoubleCounted(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	// Target node has capacity for exactly 1 sandbox (1000m CPU, 1024MB RAM, 1024MB disk).
	for _, nid := range []string{"nod_src", "nod_dst"} {
		n := &model.Node{
			ObjectMeta: model.ObjectMeta{ID: nid, Name: nid, TenantID: "system"},
			Status: model.NodeStatus{
				Phase: "Ready",
				Allocatable: model.ResourceVector{
					MilliVCPU: 1000,
					MemoryMB:  1024,
					DiskMB:    1024,
				},
			},
		}
		if err := s.Create(ctx, model.KindNode, n); err != nil {
			t.Fatalf("create node %s: %v", nid, err)
		}
	}

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_mig", TenantID: "t1", Name: "sbx-mig"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 1024},
			},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_src"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	// Migration in Phase=Reserving with TargetNodeID pre-set and empty TargetClaimID.
	mig := &model.Migration{
		ObjectMeta: model.ObjectMeta{ID: "mig_1", TenantID: "t1"},
		Spec:       model.MigrationSpec{SandboxID: sbx.ID, TargetNodeID: "nod_dst"},
		Status: model.MigrationStatus{
			Phase:         "Reserving",
			SourceNodeID:  "nod_src",
			TargetNodeID:  "nod_dst",
			TargetClaimID: "",
		},
	}
	if err := s.Create(ctx, model.KindMigration, mig); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	ledger := NewLedger(s)
	alloc, err := ledger.AllocatedForNode(ctx, "nod_dst")
	if err != nil {
		t.Fatalf("AllocatedForNode: %v", err)
	}
	if !alloc.IsZero() {
		t.Fatalf("expected 0 allocated on nod_dst before TargetClaimID is set, got %+v", alloc)
	}

	fw := NewFramework(s, ledger)
	if err := fw.ReserveMigrationTarget(ctx, mig.ID, "nod_dst"); err != nil {
		t.Fatalf("ReserveMigrationTarget must succeed with 1x capacity, got: %v", err)
	}
	alloc, _ = ledger.AllocatedForNode(ctx, "nod_dst")
	if alloc.MilliVCPU != 1000 {
		t.Fatalf("expected 1000m allocated after claim, got %+v", alloc)
	}
}

func TestHardVolumeLocalityFilter(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	// nod_a is nearly full, nod_b is completely empty — but volume is bound to nod_a.
	nA := &model.Node{
		ObjectMeta: model.ObjectMeta{ID: "nod_a", TenantID: "system"},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Allocatable: model.ResourceVector{MilliVCPU: 2000, MemoryMB: 2048, DiskMB: 10000},
		},
	}
	nB := &model.Node{
		ObjectMeta: model.ObjectMeta{ID: "nod_b", TenantID: "system"},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Allocatable: model.ResourceVector{MilliVCPU: 8000, MemoryMB: 8192, DiskMB: 50000},
		},
	}
	for _, n := range []*model.Node{nA, nB} {
		if err := s.Create(ctx, model.KindNode, n); err != nil {
			t.Fatalf("create node: %v", err)
		}
	}

	vol := &model.Volume{
		ObjectMeta: model.ObjectMeta{ID: "vol_local", TenantID: "t1"},
		Spec:       model.VolumeSpec{SizeMB: 512},
		Binding:    &model.VolumeBinding{NodeID: "nod_a"},
	}
	if err := s.Create(ctx, model.KindVolume, vol); err != nil {
		t.Fatalf("create volume: %v", err)
	}

	fw := NewFramework(s, NewLedger(s))
	res, err := fw.Schedule(ctx, &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                "sbx_vol",
		TenantID:          "t1",
		RequiredResources: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 512},
		VolumeIDs:         []string{vol.ID},
	})
	if err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	if res.NodeID != "nod_a" {
		t.Fatalf("expected hard VolumeLocalityFilter to pick nod_a, got %s", res.NodeID)
	}
	if res.FeasibleNodes != 1 {
		t.Fatalf("expected exactly 1 feasible node (nod_b filtered out), got %d", res.FeasibleNodes)
	}
}

func TestLedgerRetainsDeletingAndPausedCapacity(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	// Deleting sandbox with finalizer still holds DiskMB (and compute while Running).
	sbxDel := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_del", TenantID: "t1", Finalizers: []string{model.FinalizerSandboxCleanup}},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Resources:    model.ResourceRequirements{Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024}},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_1"},
		Status:  model.SandboxStatus{Phase: "Running"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbxDel); err != nil {
		t.Fatalf("create sbxDel: %v", err)
	}
	if _, err := s.Delete(ctx, model.KindSandbox, sbxDel.ID); err != nil {
		t.Fatalf("delete sbxDel: %v", err)
	}

	// Paused (non-hibernated) sandbox holds DiskMB + MemoryMB + GPUs.
	sbxPaused := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_paused", TenantID: "t1"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateSuspended,
			Resources:    model.ResourceRequirements{Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 2048, DiskMB: 2048, GPUs: 1}},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_1"},
		Status:  model.SandboxStatus{Phase: "Suspended"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbxPaused); err != nil {
		t.Fatalf("create sbxPaused: %v", err)
	}

	// Deleting volume with finalizer still holds DiskMB.
	volDel := &model.Volume{
		ObjectMeta: model.ObjectMeta{ID: "vol_del", TenantID: "t1", Finalizers: []string{model.FinalizerStorageCleanup}},
		Spec:       model.VolumeSpec{SizeMB: 4096},
		Binding:    &model.VolumeBinding{NodeID: "nod_1"},
	}
	if err := s.Create(ctx, model.KindVolume, volDel); err != nil {
		t.Fatalf("create volDel: %v", err)
	}
	if _, err := s.Delete(ctx, model.KindVolume, volDel.ID); err != nil {
		t.Fatalf("delete volDel: %v", err)
	}

	alloc, err := NewLedger(s).AllocatedForNode(ctx, "nod_1")
	if err != nil {
		t.Fatalf("AllocatedForNode: %v", err)
	}
	if alloc.DiskMB != 1024+2048+4096 {
		t.Fatalf("expected DiskMB=%d, got %d", 1024+2048+4096, alloc.DiskMB)
	}
	if alloc.MemoryMB != 512+2048 || alloc.GPUs != 1 {
		t.Fatalf("expected MemoryMB=2560 GPUs=1, got %+v", alloc)
	}
}

func TestDRRQueueCloseUnblocksMultipleWaiters(t *testing.T) {
	q := NewDRRQueue(nil)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := q.Pop(ctx)
			errs <- err
		}()
	}
	time.Sleep(25 * time.Millisecond)
	q.Close()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != ErrQueueClosed {
			t.Fatalf("expected ErrQueueClosed, got %v", err)
		}
	}
}
