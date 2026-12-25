package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func makeReadyNode(id, poolID string, allocatable model.ResourceVector, runtimes ...model.RuntimeKind) *model.Node {
	caps := make([]model.RuntimeCapability, 0, len(runtimes))
	for _, rt := range runtimes {
		caps = append(caps, model.RuntimeCapability{Name: rt, Available: true})
	}
	if len(caps) == 0 {
		caps = []model.RuntimeCapability{
			{Name: model.RuntimeFirecracker, Available: true},
			{Name: model.RuntimeQEMU, Available: true},
			{Name: model.RuntimePodman, Available: true},
		}
	}
	return &model.Node{
		ObjectMeta: model.ObjectMeta{
			ID:   id,
			Name: id,
		},
		Spec: model.NodeSpec{
			PoolID: poolID,
		},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Capacity:    allocatable,
			Allocatable: allocatable,
			Runtimes:    caps,
		},
	}
}

func TestDRRFairness(t *testing.T) {
	metrics := telemetry.NewComputeMetrics(nil)
	q := NewDRRQueue(metrics)
	defer q.Close()

	// Tenant A enqueues 50 items; Tenant B enqueues 5 items.
	for i := 0; i < 50; i++ {
		ok := q.Push(SchedulableItem{
			Kind:     model.KindSandbox,
			ID:       fmt.Sprintf("sbx_a_%02d", i),
			TenantID: "tenant-a",
			Cost:     1,
		})
		if !ok {
			t.Fatalf("expected Push for tenant-a item %d to succeed", i)
		}
	}
	// Duplicate push must be deduplicated.
	if q.Push(SchedulableItem{Kind: model.KindSandbox, ID: "sbx_a_00", TenantID: "tenant-a", Cost: 1}) {
		t.Fatalf("expected duplicate Push to be rejected")
	}

	for i := 0; i < 5; i++ {
		if !q.Push(SchedulableItem{
			Kind:     model.KindSandbox,
			ID:       fmt.Sprintf("sbx_b_%02d", i),
			TenantID: "tenant-b",
			Cost:     1,
		}) {
			t.Fatalf("expected Push for tenant-b item %d to succeed", i)
		}
	}

	if q.Len() != 55 {
		t.Fatalf("expected total queue len 55, got %d", q.Len())
	}

	ctx := context.Background()
	firstTen := make([]string, 0, 10)
	bServedInFirstTen := 0
	for i := 0; i < 10; i++ {
		item, err := q.Pop(ctx)
		if err != nil {
			t.Fatalf("Pop %d: %v", i, err)
		}
		firstTen = append(firstTen, item.TenantID)
		if item.TenantID == "tenant-b" {
			bServedInFirstTen++
		}
	}

	// Tenant B must be served immediately (all 5 items within the first 10 pops, never starved behind A's 50).
	if bServedInFirstTen != 5 {
		t.Fatalf("expected all 5 tenant-b items served in first 10 pops, got %d (order: %v)", bServedInFirstTen, firstTen)
	}
	if firstTen[1] != "tenant-b" && firstTen[0] != "tenant-b" {
		t.Fatalf("expected tenant-b to be served immediately, got first 10: %v", firstTen)
	}

	// Weighted DRR test: tenant-hi (weight 200) vs tenant-lo (weight 100) should serve 2:1.
	wq := NewDRRQueue(nil)
	defer wq.Close()
	wq.SetTenantWeight("tenant-lo", 100)
	wq.SetTenantWeight("tenant-hi", 200)
	for i := 0; i < 10; i++ {
		wq.Push(SchedulableItem{Kind: model.KindSandbox, ID: fmt.Sprintf("lo_%d", i), TenantID: "tenant-lo", Cost: 100})
		wq.Push(SchedulableItem{Kind: model.KindSandbox, ID: fmt.Sprintf("hi_%d", i), TenantID: "tenant-hi", Cost: 100})
	}
	hiCount, loCount := 0, 0
	for i := 0; i < 9; i++ {
		item, err := wq.Pop(ctx)
		if err != nil {
			t.Fatalf("weighted Pop %d: %v", i, err)
		}
		if item.TenantID == "tenant-hi" {
			hiCount++
		} else {
			loCount++
		}
	}
	if hiCount != 6 || loCount != 3 {
		t.Fatalf("expected 6:3 weighted ratio for 200:100 weights, got %d:%d", hiCount, loCount)
	}
}

func TestAuthoritativeAllocatedLedger(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	metrics := telemetry.NewComputeMetrics(nil)
	sysReserved := model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024}
	ledger := NewLedger(s, LedgerOptions{
		SystemReserved: sysReserved,
		Metrics:        metrics,
	})

	// Node with Capacity set and Allocatable unset -> falls back to Capacity - SystemReserved.
	node := &model.Node{
		ObjectMeta: model.ObjectMeta{ID: "nod_1", Name: "node-1"},
		Status: model.NodeStatus{
			Phase: "Ready",
			Capacity: model.ResourceVector{
				MilliVCPU: 4500,
				MemoryMB:  4608,
				DiskMB:    21024,
				GPUs:      2,
			},
			// Simulated noisy heartbeat ActualUsage telemetry.
			ActualUsage: model.ResourceVector{
				MilliVCPU: 3900,
				MemoryMB:  3900,
				DiskMB:    15000,
			},
		},
	}
	if err := s.Create(ctx, model.KindNode, node); err != nil {
		t.Fatalf("Create node: %v", err)
	}

	// Stopped bound sandbox -> DiskMB ONLY.
	stoppedSbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_stopped", TenantID: "tnt_1", Name: "stopped"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateStopped,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 4096, IOPS: 500, NetMbps: 100, GPUs: 1},
			},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_1", BoundAt: time.Now().UTC(), Epoch: 1},
		Status:  model.SandboxStatus{Phase: "Stopped"},
	}
	if err := s.Create(ctx, model.KindSandbox, stoppedSbx); err != nil {
		t.Fatalf("Create stoppedSbx: %v", err)
	}

	// Running bound sandbox -> DiskMB + compute.
	runningSbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_running", TenantID: "tnt_1", Name: "running"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1500, MemoryMB: 1024, DiskMB: 2048, IOPS: 200, NetMbps: 50, GPUs: 1},
			},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_1", BoundAt: time.Now().UTC(), Epoch: 1},
		Status:  model.SandboxStatus{Phase: "Running"},
	}
	if err := s.Create(ctx, model.KindSandbox, runningSbx); err != nil {
		t.Fatalf("Create runningSbx: %v", err)
	}

	// Suspending sandbox with DesiredState=Stopped -> still counts compute because Phase=Suspending.
	suspendingSbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_susp", TenantID: "tnt_1", Name: "suspending"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateStopped,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024},
			},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_1", BoundAt: time.Now().UTC(), Epoch: 1},
		Status:  model.SandboxStatus{Phase: "Suspending"},
	}
	if err := s.Create(ctx, model.KindSandbox, suspendingSbx); err != nil {
		t.Fatalf("Create suspendingSbx: %v", err)
	}

	// Bound Volume -> DiskMB = SizeMB.
	vol := &model.Volume{
		ObjectMeta: model.ObjectMeta{ID: "vol_1", TenantID: "tnt_1", Name: "data"},
		Spec:       model.VolumeSpec{SizeMB: 3000},
		Binding:    &model.VolumeBinding{NodeID: "nod_1", BoundAt: time.Now().UTC()},
	}
	if err := s.Create(ctx, model.KindVolume, vol); err != nil {
		t.Fatalf("Create vol: %v", err)
	}

	nc, err := ledger.NodeCapacity(ctx, "nod_1")
	if err != nil {
		t.Fatalf("NodeCapacity: %v", err)
	}

	wantAllocatable := model.ResourceVector{MilliVCPU: 4000, MemoryMB: 4096, DiskMB: 20000, GPUs: 2}
	if nc.Allocatable != wantAllocatable {
		t.Fatalf("Allocatable = %+v, want %+v", nc.Allocatable, wantAllocatable)
	}

	// Expected Allocated:
	// CPU: 0 (stopped) + 1500 (running) + 500 (suspending) = 2000
	// Mem: 0 + 1024 + 512 = 1536
	// Disk: 4096 + 2048 + 1024 + 3000 (vol) = 10168
	// IOPS: 200, NetMbps: 50, GPUs: 1
	wantAllocated := model.ResourceVector{MilliVCPU: 2000, MemoryMB: 1536, DiskMB: 10168, IOPS: 200, NetMbps: 50, GPUs: 1}
	if nc.Allocated != wantAllocated {
		t.Fatalf("Allocated = %+v, want %+v", nc.Allocated, wantAllocated)
	}

	if err := ledger.SyncNodeAllocatedStatus(ctx); err != nil {
		t.Fatalf("SyncNodeAllocatedStatus: %v", err)
	}

	var updatedNode model.Node
	if err := s.Get(ctx, model.KindNode, "nod_1", &updatedNode); err != nil {
		t.Fatalf("Get node: %v", err)
	}
	if updatedNode.Status.Allocated != wantAllocated {
		t.Fatalf("Node.Status.Allocated = %+v, want %+v", updatedNode.Status.Allocated, wantAllocated)
	}
	// Verify ActualUsage was preserved and NEVER overwrote Allocated.
	if updatedNode.Status.ActualUsage.MilliVCPU != 3900 {
		t.Fatalf("expected ActualUsage to be preserved, got %+v", updatedNode.Status.ActualUsage)
	}

	rendered := metrics.Registry.Render()
	if !strings.Contains(rendered, `compute_node_allocated{node_id="nod_1",resource="milli_vcpu"} 2000`) {
		t.Fatalf("missing expected compute_node_allocated metric in:\n%s", rendered)
	}
	if !strings.Contains(rendered, `compute_node_allocatable{node_id="nod_1",resource="milli_vcpu"} 4000`) {
		t.Fatalf("missing expected compute_node_allocatable metric in:\n%s", rendered)
	}
}

func TestReserveStartConcurrentNoOvercommit(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ledger := NewLedger(s)

	// Node has room for 2 running sandboxes (2000m CPU, 2048MB RAM) and plenty of disk.
	node := makeReadyNode("nod_race", "default", model.ResourceVector{
		MilliVCPU: 2000,
		MemoryMB:  2048,
		DiskMB:    50000,
	})
	if err := s.Create(ctx, model.KindNode, node); err != nil {
		t.Fatalf("Create node: %v", err)
	}

	const totalSandboxes = 6
	ids := make([]string, totalSandboxes)
	for i := 0; i < totalSandboxes; i++ {
		sbx := &model.Sandbox{
			ObjectMeta: model.ObjectMeta{
				ID:       fmt.Sprintf("sbx_race_%d", i),
				TenantID: "tnt_1",
				Name:     fmt.Sprintf("race-%d", i),
			},
			Spec: model.SandboxSpec{
				DesiredState: model.DesiredStateStopped,
				Runtime:      model.RuntimeFirecracker,
				ImageRef:     "ubuntu",
				Resources: model.ResourceRequirements{
					Requests: model.ResourceVector{
						MilliVCPU: 1000,
						MemoryMB:  1024,
						DiskMB:    2048,
					},
				},
			},
			Binding: &model.SandboxBinding{NodeID: "nod_race", BoundAt: time.Now().UTC(), Epoch: 1},
			Status:  model.SandboxStatus{Phase: "Stopped"},
		}
		if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
			t.Fatalf("Create sandbox %d: %v", i, err)
		}
		ids[i] = sbx.ID
	}

	var succeeded atomic.Int32
	var insufficient atomic.Int32
	var otherErrs atomic.Int32

	startGate := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(sbxID string) {
			defer wg.Done()
			<-startGate
			err := ledger.ReserveStart(ctx, sbxID)
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, ErrInsufficientCapacity):
				insufficient.Add(1)
			default:
				otherErrs.Add(1)
				t.Errorf("unexpected ReserveStart error for %s: %v", sbxID, err)
			}
		}(id)
	}
	close(startGate)
	wg.Wait()

	if otherErrs.Load() != 0 {
		t.Fatalf("expected 0 unexpected errors, got %d", otherErrs.Load())
	}
	if succeeded.Load() != 2 || insufficient.Load() != totalSandboxes-2 {
		t.Fatalf("expected 2 succeeded and %d insufficient, got succeeded=%d insufficient=%d",
			totalSandboxes-2, succeeded.Load(), insufficient.Load())
	}

	allocated, err := ledger.AllocatedForNode(ctx, "nod_race")
	if err != nil {
		t.Fatalf("AllocatedForNode: %v", err)
	}
	if allocated.MilliVCPU != 2000 || allocated.MemoryMB != 2048 {
		t.Fatalf("overcommit detected: allocated=%+v", allocated)
	}
}

func TestFilterPlugins(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ledger := NewLedger(s)
	fw := NewFramework(s, ledger)

	baseCap := model.ResourceVector{MilliVCPU: 4000, MemoryMB: 8192, DiskMB: 50000}

	// Node 1: NotReady.
	n1 := makeReadyNode("nod_notready", "pool-a", baseCap, model.RuntimeFirecracker)
	n1.Status.Phase = "NotReady"

	// Node 2: Ready, has MemoryPressure NoSchedule taint.
	n2 := makeReadyNode("nod_mempressure", "pool-a", baseCap, model.RuntimeFirecracker)
	n2.Spec.Taints = []model.Taint{
		{Key: "node.compute.io/memory-pressure", Value: "true", Effect: model.TaintEffectNoSchedule},
	}

	// Node 3: Ready, has DiskPressure NoExecute taint.
	n3 := makeReadyNode("nod_diskpressure", "pool-a", baseCap, model.RuntimeFirecracker)
	n3.Spec.Taints = []model.Taint{
		{Key: "node.compute.io/disk-pressure", Value: "true", Effect: model.TaintEffectNoExecute},
	}

	// Node 4: Ready, pool-b, only Podman runtime, label gpu=false.
	n4 := makeReadyNode("nod_podman_b", "pool-b", baseCap, model.RuntimePodman)
	n4.Spec.Labels = map[string]string{"zone": "eu-west"}

	// Node 5: Ready, pool-a, Firecracker + QEMU, label zone=us-east.
	n5 := makeReadyNode("nod_good", "pool-a", baseCap, model.RuntimeFirecracker, model.RuntimeQEMU)
	n5.Spec.Labels = map[string]string{"zone": "us-east"}

	for _, n := range []*model.Node{n1, n2, n3, n4, n5} {
		if err := s.Create(ctx, model.KindNode, n); err != nil {
			t.Fatalf("Create node %s: %v", n.ID, err)
		}
	}

	// 1. Standard Firecracker request in pool-a with zone=us-east -> must pick nod_good and reject others.
	req := &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                "sbx_1",
		RequiredResources: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 2048},
		Runtime:           model.RuntimeFirecracker,
		Placement: model.PlacementSpec{
			PoolID:       "pool-a",
			NodeSelector: map[string]string{"zone": "us-east"},
		},
	}
	res, err := fw.Schedule(ctx, req)
	if err != nil {
		t.Fatalf("Schedule standard: %v", err)
	}
	if res.NodeID != "nod_good" {
		t.Fatalf("expected nod_good, got %s", res.NodeID)
	}
	if !strings.Contains(res.FilteredReasons["nod_notready"], "NodeNotReady") {
		t.Fatalf("expected NodeNotReady for nod_notready, got %q", res.FilteredReasons["nod_notready"])
	}
	if !strings.Contains(res.FilteredReasons["nod_mempressure"], "TaintNotTolerated") {
		t.Fatalf("expected TaintNotTolerated for nod_mempressure, got %q", res.FilteredReasons["nod_mempressure"])
	}
	if !strings.Contains(res.FilteredReasons["nod_diskpressure"], "TaintNotTolerated") {
		t.Fatalf("expected TaintNotTolerated for nod_diskpressure, got %q", res.FilteredReasons["nod_diskpressure"])
	}
	if !strings.Contains(res.FilteredReasons["nod_podman_b"], "RuntimeUnavailable") {
		t.Fatalf("expected RuntimeUnavailable for nod_podman_b, got %q", res.FilteredReasons["nod_podman_b"])
	}

	// 2. Request targeting nod_mempressure WITH matching MemoryPressure toleration -> succeeds!
	reqTol := &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                "sbx_2",
		RequiredResources: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 2048},
		Runtime:           model.RuntimeFirecracker,
		Placement: model.PlacementSpec{
			NodeID: "nod_mempressure",
			Tolerations: []model.Toleration{
				{Key: "node.compute.io/memory-pressure", Operator: "Exists", Effect: model.TaintEffectNoSchedule},
			},
		},
	}
	resTol, err := fw.Schedule(ctx, reqTol)
	if err != nil {
		t.Fatalf("Schedule with toleration: %v", err)
	}
	if resTol.NodeID != "nod_mempressure" {
		t.Fatalf("expected nod_mempressure, got %s", resTol.NodeID)
	}

	// 3. Request targeting nod_diskpressure WITHOUT toleration -> rejected!
	reqNoTol := &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                "sbx_3",
		RequiredResources: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 2048},
		Runtime:           model.RuntimeFirecracker,
		Placement:         model.PlacementSpec{NodeID: "nod_diskpressure"},
	}
	if _, err := fw.Schedule(ctx, reqNoTol); !errors.Is(err, ErrNoNodesAvailable) {
		t.Fatalf("expected ErrNoNodesAvailable for untolerated DiskPressure taint, got %v", err)
	}

	// 4. Request for Podman in pool-b -> selects nod_podman_b.
	reqPodman := &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                "sbx_4",
		RequiredResources: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024},
		Runtime:           model.RuntimePodman,
		Placement:         model.PlacementSpec{PoolID: "pool-b"},
	}
	resPodman, err := fw.Schedule(ctx, reqPodman)
	if err != nil {
		t.Fatalf("Schedule podman: %v", err)
	}
	if resPodman.NodeID != "nod_podman_b" {
		t.Fatalf("expected nod_podman_b, got %s", resPodman.NodeID)
	}
}

func TestLocalityAndScoringStrategies(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ledger := NewLedger(s)

	// Two equal nodes.
	nA := makeReadyNode("nod_a", "default", model.ResourceVector{MilliVCPU: 4000, MemoryMB: 8192, DiskMB: 50000})
	nB := makeReadyNode("nod_b", "default", model.ResourceVector{MilliVCPU: 4000, MemoryMB: 8192, DiskMB: 50000})
	if err := s.Create(ctx, model.KindNode, nA); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, model.KindNode, nB); err != nil {
		t.Fatal(err)
	}

	// Cache artifact "ubuntu-24.04" on nod_b and bind volume vol_local on nod_b.
	art := &model.Artifact{
		ObjectMeta: model.ObjectMeta{ID: "art_ubuntu", Name: "ubuntu-24.04"},
		Spec:       model.ArtifactSpec{Digest: "sha256:abc", Kind: model.ArtifactKindRootFSExt4},
		Status:     model.ArtifactStatus{Phase: "Ready", CachedNodes: []string{"nod_b"}},
	}
	if err := s.Create(ctx, model.KindArtifact, art); err != nil {
		t.Fatal(err)
	}
	vol := &model.Volume{
		ObjectMeta: model.ObjectMeta{ID: "vol_local", TenantID: "tnt_1", Name: "local-vol"},
		Spec:       model.VolumeSpec{SizeMB: 1000},
		Binding:    &model.VolumeBinding{NodeID: "nod_b", BoundAt: time.Now().UTC()},
	}
	if err := s.Create(ctx, model.KindVolume, vol); err != nil {
		t.Fatal(err)
	}

	fw := NewFramework(s, ledger, FrameworkOptions{Strategy: StrategyLeastAllocated})
	res, err := fw.Schedule(ctx, &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                "sbx_loc",
		RequiredResources: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 1024},
		Runtime:           model.RuntimeFirecracker,
		ImageRef:          "ubuntu-24.04",
		VolumeIDs:         []string{"vol_local"},
	})
	if err != nil {
		t.Fatalf("Schedule locality: %v", err)
	}
	if res.NodeID != "nod_b" {
		t.Fatalf("expected LocalityAffinityScorer to pick nod_b, got %s", res.NodeID)
	}
}

func TestMigrationDualCapacityClaim(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	metrics := telemetry.NewComputeMetrics(nil)
	ledger := NewLedger(s, LedgerOptions{Metrics: metrics})
	fw := NewFramework(s, ledger, FrameworkOptions{Metrics: metrics})

	nodeCap := model.ResourceVector{MilliVCPU: 2000, MemoryMB: 2048, DiskMB: 20000}
	if err := s.Create(ctx, model.KindNode, makeReadyNode("nod_src", "default", nodeCap)); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, model.KindNode, makeReadyNode("nod_dst", "default", nodeCap)); err != nil {
		t.Fatal(err)
	}

	// Sandbox running on nod_src consuming 2000m CPU, 2048MB RAM, 10000MB Disk.
	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_mig", TenantID: "tnt_1", Name: "mig-box"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 2000, MemoryMB: 2048, DiskMB: 10000},
			},
		},
		Binding: &model.SandboxBinding{NodeID: "nod_src", BoundAt: time.Now().UTC(), Epoch: 1},
		Status:  model.SandboxStatus{Phase: "Running"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatal(err)
	}

	// Create pending Migration for sbx_mig.
	mig := &model.Migration{
		ObjectMeta: model.ObjectMeta{ID: "mig_1", TenantID: "tnt_1", Name: "mig-1"},
		Spec: model.MigrationSpec{
			SandboxID:    sbx.ID,
			TargetNodeID: "nod_dst",
			Strategy:     model.MigrationStrategyCold,
		},
		Status: model.MigrationStatus{Phase: "Pending"},
	}
	if err := s.Create(ctx, model.KindMigration, mig); err != nil {
		t.Fatal(err)
	}

	// Reserve target node atomically.
	if err := fw.ReserveMigrationTarget(ctx, mig.ID, "nod_dst"); err != nil {
		t.Fatalf("ReserveMigrationTarget: %v", err)
	}

	// Verify BOTH nod_src and nod_dst now have the sandbox's capacity claimed (dual capacity claim).
	srcAlloc, err := ledger.AllocatedForNode(ctx, "nod_src")
	if err != nil {
		t.Fatal(err)
	}
	dstAlloc, err := ledger.AllocatedForNode(ctx, "nod_dst")
	if err != nil {
		t.Fatal(err)
	}
	if srcAlloc.MilliVCPU != 2000 || dstAlloc.MilliVCPU != 2000 || dstAlloc.DiskMB != 10000 {
		t.Fatalf("expected dual claim on src and dst, got src=%+v dst=%+v", srcAlloc, dstAlloc)
	}

	// Attempting to schedule another sandbox onto nod_dst must fail (prevents overbooking target node).
	otherSbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_other", TenantID: "tnt_1", Name: "other"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 1024},
			},
			Placement: model.PlacementSpec{NodeID: "nod_dst"},
		},
	}
	if err := s.Create(ctx, model.KindSandbox, otherSbx); err != nil {
		t.Fatal(err)
	}
	_, err = fw.Schedule(ctx, &ScheduleRequest{
		Kind:              model.KindSandbox,
		ID:                otherSbx.ID,
		RequiredResources: SandboxRequiredForBind(otherSbx),
		Placement:         otherSbx.Spec.Placement,
		Runtime:           otherSbx.Spec.Runtime,
	})
	if !errors.Is(err, ErrNoNodesAvailable) {
		t.Fatalf("expected ErrNoNodesAvailable on overbooked migration target, got %v", err)
	}
	if err := fw.BindSandbox(ctx, otherSbx.ID, "nod_dst"); !errors.Is(err, ErrInsufficientCapacity) {
		t.Fatalf("expected ErrInsufficientCapacity on BindSandbox to migration target, got %v", err)
	}
}

func TestWatchDrivenSchedulerLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := openTestStore(t)
	metrics := telemetry.NewComputeMetrics(nil)
	sched := New(s, Options{
		Strategy:     StrategyLeastAllocated,
		Metrics:      metrics,
		SyncInterval: 50 * time.Millisecond,
	})

	// Seed a small node before starting the scheduler.
	smallNode := makeReadyNode("nod_small", "default", model.ResourceVector{
		MilliVCPU: 2000,
		MemoryMB:  2048,
		DiskMB:    10000,
	})
	if err := s.Create(ctx, model.KindNode, smallNode); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- sched.Run(ctx)
	}()

	// Create a sandbox that fits on nod_small, a volume that fits, and a huge sandbox that doesn't fit yet.
	smallSbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_fit", TenantID: "tnt_1", Name: "fit"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 2048},
			},
		},
	}
	vol := &model.Volume{
		ObjectMeta: model.ObjectMeta{ID: "vol_fit", TenantID: "tnt_1", Name: "vol-fit"},
		Spec:       model.VolumeSpec{SizeMB: 2000, StorageClass: "local-ext4"},
	}
	bigSbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_big", TenantID: "tnt_1", Name: "big"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 4000, MemoryMB: 4096, DiskMB: 4096},
			},
		},
	}

	if err := s.Create(ctx, model.KindSandbox, smallSbx); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, model.KindVolume, vol); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, model.KindSandbox, bigSbx); err != nil {
		t.Fatal(err)
	}

	// Wait for smallSbx and vol to bind, and bigSbx to be marked Unschedulable.
	waitUntil(t, 3*time.Second, func() bool {
		var gotSmall, gotBig model.Sandbox
		var gotVol model.Volume
		if err := s.Get(ctx, model.KindSandbox, smallSbx.ID, &gotSmall); err != nil {
			return false
		}
		if err := s.Get(ctx, model.KindVolume, vol.ID, &gotVol); err != nil {
			return false
		}
		if err := s.Get(ctx, model.KindSandbox, bigSbx.ID, &gotBig); err != nil {
			return false
		}
		if gotSmall.Binding == nil || gotSmall.Binding.NodeID != "nod_small" {
			return false
		}
		if gotVol.Binding == nil || gotVol.Binding.NodeID != "nod_small" {
			return false
		}
		for _, c := range gotBig.Status.Conditions {
			if c.Type == "Scheduled" && c.Status == model.ConditionFalse && c.Reason == "Unschedulable" {
				return true
			}
		}
		return false
	})

	// Now add a larger node; the watch loop should automatically schedule bigSbx onto nod_big.
	bigNode := makeReadyNode("nod_big", "default", model.ResourceVector{
		MilliVCPU: 8000,
		MemoryMB:  16384,
		DiskMB:    50000,
	})
	if err := s.Create(ctx, model.KindNode, bigNode); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 3*time.Second, func() bool {
		var gotBig model.Sandbox
		if err := s.Get(ctx, model.KindSandbox, bigSbx.ID, &gotBig); err != nil {
			return false
		}
		return gotBig.Binding != nil && gotBig.Binding.NodeID == "nod_big"
	})

	// Graceful shutdown.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Scheduler.Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Scheduler.Run did not shut down cleanly")
	}

	rendered := metrics.Registry.Render()
	if !strings.Contains(rendered, `compute_scheduler_bind_total{kind="Sandbox",result="bound"}`) {
		t.Fatalf("expected compute_scheduler_bind_total metric in:\n%s", rendered)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}
