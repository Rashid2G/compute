package controller_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/controller"
	"github.com/Rashid2G/compute/internal/controller/artifact"
	"github.com/Rashid2G/compute/internal/controller/ingress"
	"github.com/Rashid2G/compute/internal/controller/job"
	"github.com/Rashid2G/compute/internal/controller/migration"
	"github.com/Rashid2G/compute/internal/controller/network"
	"github.com/Rashid2G/compute/internal/controller/node"
	"github.com/Rashid2G/compute/internal/controller/volume"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newTestDeps(s *store.Store, now func() time.Time) controller.Deps {
	return controller.Deps{
		Store:   s,
		Metrics: telemetry.NewComputeMetrics(nil),
		Logger:  slog.Default(),
		Now:     now,
	}
}

func hasTaint(taints []model.Taint, key string, effect model.TaintEffect) bool {
	for _, t := range taints {
		if t.Key == key && t.Effect == effect {
			return true
		}
	}
	return false
}

func findCondition(conds []model.Condition, typ string) *model.Condition {
	for i := range conds {
		if conds[i].Type == typ {
			return &conds[i]
		}
	}
	return nil
}

func TestNodeController_LeaseExpiryReconnectAndPressure(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ctrl := node.New(newTestDeps(s, func() time.Time { return now }), node.Options{})

	n := &model.Node{
		ObjectMeta: model.ObjectMeta{Name: "laptop-1", TenantID: "tnt_sys"},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Capacity:    model.ResourceVector{MilliVCPU: 8000, MemoryMB: 16000, DiskMB: 100000},
			Allocatable: model.ResourceVector{MilliVCPU: 7000, MemoryMB: 10000, DiskMB: 50000},
			Allocated:   model.ResourceVector{MilliVCPU: 2000, MemoryMB: 4000, DiskMB: 10000},
			ActualUsage: model.ResourceVector{MemoryMB: 2000, DiskMB: 10000},
		},
	}
	if err := s.Create(ctx, model.KindNode, n); err != nil {
		t.Fatalf("create node: %v", err)
	}

	lease := &model.NodeLease{
		ObjectMeta: model.ObjectMeta{Name: n.ID, TenantID: "tnt_sys"},
		Spec: model.NodeLeaseSpec{
			NodeID:           n.ID,
			HolderID:         n.ID,
			LeaseDurationSec: 15,
			RenewTime:        now,
		},
	}
	if err := s.Create(ctx, model.KindNodeLease, lease); err != nil {
		t.Fatalf("create lease: %v", err)
	}

	// 1. Active lease -> Ready, no unreachable taint.
	if err := ctrl.Reconcile(ctx, n.ID); err != nil {
		t.Fatalf("reconcile active: %v", err)
	}
	var got model.Node
	if err := s.Get(ctx, model.KindNode, n.ID, &got); err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.Status.Phase != "Ready" {
		t.Fatalf("expected Ready, got %q", got.Status.Phase)
	}
	if hasTaint(got.Spec.Taints, node.TaintKeyUnreachable, model.TaintEffectNoExecute) {
		t.Fatal("unexpected unreachable taint while lease is active")
	}

	// 2. Lease expires -> NotReady, Ready=False (LeaseExpired), unreachable:NoExecute taint.
	now = now.Add(20 * time.Second)
	if err := ctrl.Reconcile(ctx, n.ID); err != nil {
		t.Fatalf("reconcile expired: %v", err)
	}
	if err := s.Get(ctx, model.KindNode, n.ID, &got); err != nil {
		t.Fatalf("get node: %v", err)
	}
	if got.Status.Phase != "NotReady" {
		t.Fatalf("expected NotReady, got %q", got.Status.Phase)
	}
	readyCond := findCondition(got.Status.Conditions, "Ready")
	if readyCond == nil || readyCond.Status != model.ConditionFalse || readyCond.Reason != "LeaseExpired" {
		t.Fatalf("unexpected Ready condition: %+v", readyCond)
	}
	if !hasTaint(got.Spec.Taints, node.TaintKeyUnreachable, model.TaintEffectNoExecute) {
		t.Fatal("expected unreachable:NoExecute taint when lease expired")
	}

	// 3. Lease resumes + high ActualUsage -> Ready restored, unreachable cleared,
	//    pressure NoSchedule taints added, Allocated untouched!
	if err := s.Get(ctx, model.KindNodeLease, lease.ID, lease); err != nil {
		t.Fatalf("get lease: %v", err)
	}
	if _, err := s.UpdateSpec(ctx, model.KindNodeLease, lease.ID, lease.ResourceVersion, func(cur json.RawMessage) (any, error) {
		var sp model.NodeLeaseSpec
		_ = json.Unmarshal(cur, &sp)
		sp.RenewTime = now
		return sp, nil
	}); err != nil {
		t.Fatalf("renew lease: %v", err)
	}

	statusWithPressure := got.Status
	statusWithPressure.ActualUsage.MemoryMB = 9500 // 95% of 10000
	statusWithPressure.ActualUsage.DiskMB = 48000  // 96% of 50000
	if _, err := s.UpdateStatus(ctx, model.KindNode, got.ID, got.ResourceVersion, statusWithPressure, got.Status.Phase); err != nil {
		t.Fatalf("update status: %v", err)
	}

	if err := ctrl.Reconcile(ctx, n.ID); err != nil {
		t.Fatalf("reconcile reconnect: %v", err)
	}
	var got3 model.Node
	if err := s.Get(ctx, model.KindNode, n.ID, &got3); err != nil {
		t.Fatalf("get node: %v", err)
	}
	got = got3
	if got.Status.Phase != "Ready" {
		t.Fatalf("expected Ready after reconnect, got %q", got.Status.Phase)
	}
	if hasTaint(got.Spec.Taints, node.TaintKeyUnreachable, model.TaintEffectNoExecute) {
		t.Fatal("expected unreachable taint cleared on reconnect")
	}
	if !hasTaint(got.Spec.Taints, node.TaintKeyMemoryPressure, model.TaintEffectNoSchedule) {
		t.Fatal("expected memory-pressure:NoSchedule taint")
	}
	if !hasTaint(got.Spec.Taints, node.TaintKeyDiskPressure, model.TaintEffectNoSchedule) {
		t.Fatal("expected disk-pressure:NoSchedule taint")
	}
	if got.Status.Allocated.MemoryMB != 4000 || got.Status.Allocated.DiskMB != 10000 {
		t.Fatalf("Allocated must not be modified by node controller, got %+v", got.Status.Allocated)
	}
}

func TestJobController_SpawnRetryAndOutputArtifact(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ctrl := job.New(newTestDeps(s, func() time.Time { return now }), job.Options{
		ExportArtifactFunc: func(ctx context.Context, j *model.Job, _ *model.Sandbox) (*model.Artifact, error) {
			art := &model.Artifact{
				ObjectMeta: model.ObjectMeta{
					Name:     j.Spec.OutputArtifact.Name,
					TenantID: j.TenantID,
				},
				Spec: model.ArtifactSpec{
					Kind:       j.Spec.OutputArtifact.Kind,
					Arch:       j.Spec.OutputArtifact.Arch,
					Digest:     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					SizeBytes:  1024,
					BuildJobID: j.ID,
				},
				Status: model.ArtifactStatus{
					Phase: "Ready",
				},
			}
			if err := s.Create(ctx, model.KindArtifact, art); err != nil {
				return nil, err
			}
			return art, nil
		},
	})

	j := &model.Job{
		ObjectMeta: model.ObjectMeta{Name: "build-img", TenantID: "tnt_1"},
		Spec: model.JobSpec{
			Template: model.SandboxSpec{
				Runtime:  model.RuntimeFirecracker,
				ImageRef: "ubuntu-24.04",
			},
			Command: []string{"/bin/sh", "-c", "make image"},
			Env:     map[string]string{"FOO": "bar"},
			Retries: 1,
			OutputArtifact: &model.ArtifactBuildSpec{
				Name: "custom-ubuntu",
				Kind: model.ArtifactKindRootFSExt4,
				Arch: "amd64",
			},
		},
	}
	if err := s.Create(ctx, model.KindJob, j); err != nil {
		t.Fatalf("create job: %v", err)
	}

	// 1. First reconcile spawns ephemeral Sandbox attempt 1.
	if err := ctrl.Reconcile(ctx, j.ID); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	var gotJob model.Job
	if err := s.Get(ctx, model.KindJob, j.ID, &gotJob); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if gotJob.Status.Phase != job.PhaseRunning || gotJob.Status.Attempts != 1 || gotJob.Status.ActiveSandboxID == "" {
		t.Fatalf("unexpected job status after spawn: %+v", gotJob.Status)
	}

	sbx1ID := gotJob.Status.ActiveSandboxID
	var sbx1 model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, sbx1ID, &sbx1); err != nil {
		t.Fatalf("get sandbox 1: %v", err)
	}
	if sbx1.Labels[job.LabelJobID] != j.ID {
		t.Fatalf("expected label %s=%s, got %+v", job.LabelJobID, j.ID, sbx1.Labels)
	}

	// 2. Sandbox 1 fails -> job retries (PhasePending, ActiveSandboxID cleared).
	if _, err := s.UpdateStatus(ctx, model.KindSandbox, sbx1.ID, sbx1.ResourceVersion, model.SandboxStatus{Phase: job.PhaseFailed}, job.PhaseFailed); err != nil {
		t.Fatalf("fail sandbox 1: %v", err)
	}
	if err := ctrl.Reconcile(ctx, j.ID); err != nil {
		t.Fatalf("reconcile after fail: %v", err)
	}
	var gotJob2 model.Job
	if err := s.Get(ctx, model.KindJob, j.ID, &gotJob2); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if gotJob2.Status.Phase != job.PhasePending || gotJob2.Status.ActiveSandboxID != "" {
		t.Fatalf("expected Pending for retry, got %+v", gotJob2.Status)
	}

	// 3. Reconcile spawns attempt 2.
	if err := ctrl.Reconcile(ctx, j.ID); err != nil {
		t.Fatalf("reconcile retry spawn: %v", err)
	}
	var gotJob3 model.Job
	if err := s.Get(ctx, model.KindJob, j.ID, &gotJob3); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if gotJob3.Status.Attempts != 2 || gotJob3.Status.ActiveSandboxID == "" {
		t.Fatalf("expected attempt 2 running, got %+v", gotJob3.Status)
	}

	// 4. Sandbox 2 succeeds -> Job Succeeded + OutputArtifact created.
	var sbx2 model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, gotJob3.Status.ActiveSandboxID, &sbx2); err != nil {
		t.Fatalf("get sandbox 2: %v", err)
	}
	if _, err := s.UpdateStatus(ctx, model.KindSandbox, sbx2.ID, sbx2.ResourceVersion, model.SandboxStatus{Phase: job.PhaseSucceeded}, job.PhaseSucceeded); err != nil {
		t.Fatalf("succeed sandbox 2: %v", err)
	}
	if err := ctrl.Reconcile(ctx, j.ID); err != nil {
		t.Fatalf("reconcile after succeed: %v", err)
	}
	var gotJob4 model.Job
	if err := s.Get(ctx, model.KindJob, j.ID, &gotJob4); err != nil {
		t.Fatalf("get job: %v", err)
	}
	if gotJob4.Status.Phase != job.PhaseSucceeded || gotJob4.Status.ArtifactID == "" || gotJob4.Status.ExitCode == nil || *gotJob4.Status.ExitCode != 0 {
		t.Fatalf("unexpected final job status: %+v", gotJob4.Status)
	}
	var art model.Artifact
	if err := s.Get(ctx, model.KindArtifact, gotJob4.Status.ArtifactID, &art); err != nil {
		t.Fatalf("get output artifact: %v", err)
	}
	if art.Name != "custom-ubuntu" || art.Spec.BuildJobID != j.ID {
		t.Fatalf("unexpected output artifact: %+v", art)
	}
}

func TestNetworkController_IPAMUniquenessAndCleanup(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ctrl := network.New(newTestDeps(s, nil))

	netObj := &model.Network{
		ObjectMeta: model.ObjectMeta{Name: "mesh", TenantID: "tnt_1"},
		Spec: model.NetworkSpec{
			CIDR: "10.55.0.0/24",
			Mode: model.NetworkModeOverlay,
		},
	}
	if err := s.Create(ctx, model.KindNetwork, netObj); err != nil {
		t.Fatalf("create network: %v", err)
	}

	sbx1 := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "web-1", TenantID: "tnt_1"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Networks:     []model.SandboxNetworkRef{{NetworkID: netObj.ID}},
		},
	}
	sbx2 := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "web-2", TenantID: "tnt_1"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Networks:     []model.SandboxNetworkRef{{NetworkID: netObj.ID}},
		},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx1); err != nil {
		t.Fatalf("create sbx1: %v", err)
	}
	if err := s.Create(ctx, model.KindSandbox, sbx2); err != nil {
		t.Fatalf("create sbx2: %v", err)
	}

	// Bind sbx1 -> node-a, sbx2 -> node-b.
	if _, err := s.UpdateBinding(ctx, model.KindSandbox, sbx1.ID, sbx1.ResourceVersion, &model.SandboxBinding{NodeID: "nod_a", Epoch: 1}); err != nil {
		t.Fatalf("bind sbx1: %v", err)
	}
	if _, err := s.UpdateBinding(ctx, model.KindSandbox, sbx2.ID, sbx2.ResourceVersion, &model.SandboxBinding{NodeID: "nod_b", Epoch: 1}); err != nil {
		t.Fatalf("bind sbx2: %v", err)
	}

	if err := ctrl.ReconcileNetwork(ctx, netObj.ID); err != nil {
		t.Fatalf("reconcile network: %v", err)
	}

	var gotNet model.Network
	if err := s.Get(ctx, model.KindNetwork, netObj.ID, &gotNet); err != nil {
		t.Fatalf("get network: %v", err)
	}
	if gotNet.Spec.Gateway != "10.55.0.1" {
		t.Fatalf("expected gateway 10.55.0.1, got %q", gotNet.Spec.Gateway)
	}
	if gotNet.Spec.VNI < network.MinVNI || gotNet.Spec.VNI > network.MaxVNI {
		t.Fatalf("invalid VNI %d", gotNet.Spec.VNI)
	}
	if gotNet.Status.AllocatedIPs != 2 || gotNet.Status.PeerCount != 2 {
		t.Fatalf("expected AllocatedIPs=2 PeerCount=2, got %+v", gotNet.Status)
	}

	eps, _, err := store.ListTyped[model.NetworkEndpoint](ctx, s, model.KindNetworkEndpoint, store.ListFilter{})
	if err != nil {
		t.Fatalf("list endpoints: %v", err)
	}
	if len(eps) != 2 {
		t.Fatalf("expected 2 endpoints, got %d", len(eps))
	}
	if eps[0].Spec.IP == eps[1].Spec.IP {
		t.Fatalf("duplicate IP allocated: %s", eps[0].Spec.IP)
	}
	for _, ep := range eps {
		if !strings.HasPrefix(ep.Spec.MAC, "02:42:") {
			t.Fatalf("expected locally-administered MAC 02:42:..., got %q", ep.Spec.MAC)
		}
	}

	// Delete sbx1 -> marked deleting due to FinalizerNetworkCleanup.
	if _, err := s.Delete(ctx, model.KindSandbox, sbx1.ID); err != nil {
		t.Fatalf("delete sbx1: %v", err)
	}
	if err := ctrl.ReconcileSandbox(ctx, sbx1.ID); err != nil {
		t.Fatalf("reconcile deleting sbx1: %v", err)
	}
	// sbx1 should now be hard-deleted and only 1 endpoint left.
	if err := s.Get(ctx, model.KindSandbox, sbx1.ID, &model.Sandbox{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected sbx1 hard-deleted, got err=%v", err)
	}
	if err := ctrl.ReconcileNetwork(ctx, netObj.ID); err != nil {
		t.Fatalf("reconcile network after delete: %v", err)
	}
	if err := s.Get(ctx, model.KindNetwork, netObj.ID, &gotNet); err != nil {
		t.Fatalf("get network: %v", err)
	}
	if gotNet.Status.AllocatedIPs != 1 || gotNet.Status.PeerCount != 1 {
		t.Fatalf("expected AllocatedIPs=1 PeerCount=1, got %+v", gotNet.Status)
	}
}

func TestVolumeController_InUseFinalizerProtection(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ctrl := volume.New(newTestDeps(s, nil))

	vol := &model.Volume{
		ObjectMeta: model.ObjectMeta{Name: "data-1", TenantID: "tnt_1"},
		Spec:       model.VolumeSpec{SizeMB: 10240},
	}
	if err := s.Create(ctx, model.KindVolume, vol); err != nil {
		t.Fatalf("create volume: %v", err)
	}

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "db-1", TenantID: "tnt_1"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu",
			Volumes:      []model.SandboxVolumeRef{{VolumeID: vol.ID, MountPath: "/data"}},
		},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if _, err := s.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, &model.SandboxBinding{NodeID: "nod_a", Epoch: 1}); err != nil {
		t.Fatalf("bind sandbox: %v", err)
	}

	if err := ctrl.ReconcileSandbox(ctx, sbx.ID); err != nil {
		t.Fatalf("reconcile sandbox: %v", err)
	}
	if err := ctrl.ReconcileVolume(ctx, vol.ID); err != nil {
		t.Fatalf("reconcile volume: %v", err)
	}

	var gotVol model.Volume
	if err := s.Get(ctx, model.KindVolume, vol.ID, &gotVol); err != nil {
		t.Fatalf("get volume: %v", err)
	}
	if !gotVol.HasFinalizer(model.FinalizerStorageCleanup) || !gotVol.HasFinalizer(model.FinalizerVolumeInUse) {
		t.Fatalf("expected both storage-cleanup and volume-in-use finalizers, got %v", gotVol.Finalizers)
	}

	// Attempt to delete volume while mounted -> stays alive!
	if _, err := s.Delete(ctx, model.KindVolume, vol.ID); err != nil {
		t.Fatalf("delete volume: %v", err)
	}
	if err := ctrl.ReconcileVolume(ctx, vol.ID); err != nil {
		t.Fatalf("reconcile deleting volume while in use: %v", err)
	}
	if err := s.Get(ctx, model.KindVolume, vol.ID, &gotVol); err != nil {
		t.Fatalf("expected volume still present while mounted: %v", err)
	}
	if !gotVol.HasFinalizer(model.FinalizerVolumeInUse) {
		t.Fatal("expected FinalizerVolumeInUse preserved while mounted")
	}

	// Delete sandbox -> detachment -> volume deletion completes.
	if _, err := s.Delete(ctx, model.KindSandbox, sbx.ID); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	if err := ctrl.ReconcileSandbox(ctx, sbx.ID); err != nil {
		t.Fatalf("reconcile deleted sandbox: %v", err)
	}
	if err := ctrl.ReconcileVolume(ctx, vol.ID); err != nil {
		t.Fatalf("reconcile deleting volume after detach: %v", err)
	}
	if err := s.Get(ctx, model.KindVolume, vol.ID, &gotVol); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected volume hard-deleted after detach, got err=%v", err)
	}
}

func TestArtifactController_PhaseAndGC(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	var gcCalled atomic.Bool

	ctrl := artifact.New(newTestDeps(s, nil), artifact.Options{
		OnDelete: func(_ context.Context, _ *model.Artifact) error {
			gcCalled.Store(true)
			return nil
		},
	})

	art := &model.Artifact{
		ObjectMeta: model.ObjectMeta{Name: "kernel-6.1", TenantID: "tnt_1"},
		Spec: model.ArtifactSpec{
			Digest: "sha256:abc123",
			Kind:   model.ArtifactKindKernel,
		},
	}
	if err := s.Create(ctx, model.KindArtifact, art); err != nil {
		t.Fatalf("create artifact: %v", err)
	}

	if err := ctrl.Reconcile(ctx, art.ID); err != nil {
		t.Fatalf("reconcile artifact: %v", err)
	}
	var got model.Artifact
	if err := s.Get(ctx, model.KindArtifact, art.ID, &got); err != nil {
		t.Fatalf("get artifact: %v", err)
	}
	if got.Status.Phase != artifact.PhaseReady || !got.HasFinalizer(artifact.FinalizerArtifactCleanup) {
		t.Fatalf("unexpected artifact state: %+v", got)
	}

	if _, err := s.Delete(ctx, model.KindArtifact, art.ID); err != nil {
		t.Fatalf("delete artifact: %v", err)
	}
	if err := ctrl.Reconcile(ctx, art.ID); err != nil {
		t.Fatalf("reconcile deleting artifact: %v", err)
	}
	if !gcCalled.Load() {
		t.Fatal("expected GC callback invoked on artifact delete")
	}
	if err := s.Get(ctx, model.KindArtifact, art.ID, &got); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected artifact deleted after GC, got err=%v", err)
	}
}

func TestMigrationController_AtomicSwitchoverAndRollback(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	var transferred, cleaned atomic.Bool
	ctrl := migration.New(newTestDeps(s, nil), migration.Options{
		TransferFunc: func(_ context.Context, _ *model.Migration, _ *model.Sandbox) (int64, error) {
			transferred.Store(true)
			return 4096, nil
		},
		CleanupSourceFunc: func(_ context.Context, _ *model.Migration, _ *model.Sandbox) error {
			cleaned.Store(true)
			return nil
		},
	})

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "app-1", TenantID: "tnt_1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker, ImageRef: "ubuntu"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if _, err := s.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, &model.SandboxBinding{NodeID: "nod_src", Epoch: 1}); err != nil {
		t.Fatalf("bind sandbox: %v", err)
	}
	ep := &model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{Name: "app-1-ep", TenantID: "tnt_1"},
		Spec: model.NetworkEndpointSpec{
			SandboxID: sbx.ID,
			NetworkID: "net_1",
			NodeID:    "nod_src",
			IP:        "10.55.0.2",
			MAC:       "02:42:0a:37:00:02",
		},
	}
	if err := s.Create(ctx, model.KindNetworkEndpoint, ep); err != nil {
		t.Fatalf("create endpoint: %v", err)
	}

	mig := &model.Migration{
		ObjectMeta: model.ObjectMeta{Name: "mig-1", TenantID: "tnt_1"},
		Spec: model.MigrationSpec{
			SandboxID:    sbx.ID,
			TargetNodeID: "nod_dst",
			Strategy:     model.MigrationStrategyCold,
		},
	}
	if err := s.Create(ctx, model.KindMigration, mig); err != nil {
		t.Fatalf("create migration: %v", err)
	}

	// Pending -> Reserving.
	if err := ctrl.Reconcile(ctx, mig.ID); err != nil {
		t.Fatalf("step reserving: %v", err)
	}
	var gotMig model.Migration
	if err := s.Get(ctx, model.KindMigration, mig.ID, &gotMig); err != nil {
		t.Fatalf("get mig: %v", err)
	}
	if gotMig.Status.Phase != migration.PhaseReserving || gotMig.Status.SourceNodeID != "nod_src" {
		t.Fatalf("expected Reserving from nod_src, got %+v", gotMig.Status)
	}

	// Simulate scheduler assigning TargetNodeID + TargetClaimID.
	st := gotMig.Status
	st.TargetNodeID = "nod_dst"
	st.TargetClaimID = "claim_123"
	if _, err := s.UpdateStatus(ctx, model.KindMigration, mig.ID, gotMig.ResourceVersion, st, st.Phase); err != nil {
		t.Fatalf("assign target claim: %v", err)
	}

	// Drive Reserving -> Syncing -> Switching -> CleaningSource -> Succeeded.
	for i := 0; i < 4; i++ {
		if err := ctrl.Reconcile(ctx, mig.ID); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}

	if !transferred.Load() || !cleaned.Load() {
		t.Fatalf("expected transferred=%v cleaned=%v", transferred.Load(), cleaned.Load())
	}
	if err := s.Get(ctx, model.KindMigration, mig.ID, &gotMig); err != nil {
		t.Fatalf("get mig: %v", err)
	}
	if gotMig.Status.Phase != migration.PhaseSucceeded || gotMig.Status.BytesTransferred != 4096 {
		t.Fatalf("expected Succeeded with 4096 bytes, got %+v", gotMig.Status)
	}
	var sbxAfter model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, sbx.ID, &sbxAfter); err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if sbxAfter.Binding == nil || sbxAfter.Binding.NodeID != "nod_dst" || sbxAfter.Binding.Epoch != 2 {
		t.Fatalf("expected sandbox bound to nod_dst epoch=2, got %+v", sbxAfter.Binding)
	}
	if sbxAfter.HasFinalizer(model.FinalizerMigrationSource) {
		t.Fatal("expected FinalizerMigrationSource removed after cleanup")
	}
	if err := s.Get(ctx, model.KindNetworkEndpoint, ep.ID, ep); err != nil {
		t.Fatalf("get ep: %v", err)
	}
	if ep.Spec.NodeID != "nod_dst" {
		t.Fatalf("expected endpoint NodeID switched to nod_dst, got %q", ep.Spec.NodeID)
	}

	// Rollback on transfer failure.
	var rolledBack atomic.Bool
	failCtrl := migration.New(newTestDeps(s, nil), migration.Options{
		TransferFunc: func(_ context.Context, _ *model.Migration, _ *model.Sandbox) (int64, error) {
			return 0, errors.New("network dropped")
		},
		RollbackClaimFunc: func(_ context.Context, _ *model.Migration) error {
			rolledBack.Store(true)
			return nil
		},
	})
	mig2 := &model.Migration{
		ObjectMeta: model.ObjectMeta{Name: "mig-fail", TenantID: "tnt_1"},
		Spec:       model.MigrationSpec{SandboxID: sbx.ID, Strategy: model.MigrationStrategyCold},
		Status: model.MigrationStatus{
			Phase:         migration.PhaseSyncing,
			SourceNodeID:  "nod_dst",
			TargetNodeID:  "nod_src",
			TargetClaimID: "claim_456",
		},
	}
	if err := s.Create(ctx, model.KindMigration, mig2); err != nil {
		t.Fatalf("create mig2: %v", err)
	}
	if err := failCtrl.Reconcile(ctx, mig2.ID); err != nil {
		t.Fatalf("reconcile fail mig: %v", err)
	}
	if !rolledBack.Load() {
		t.Fatal("expected RollbackClaimFunc invoked on transfer failure")
	}
	if err := s.Get(ctx, model.KindMigration, mig2.ID, mig2); err != nil {
		t.Fatalf("get mig2: %v", err)
	}
	if mig2.Status.Phase != migration.PhaseFailed {
		t.Fatalf("expected Failed, got %q", mig2.Status.Phase)
	}
}

func TestIngressController_URLPhaseAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	ctrl := ingress.New(newTestDeps(s, nil), ingress.Options{BaseDomain: "compute.local"})

	sbx := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "api-1", TenantID: "tnt_1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker, ImageRef: "ubuntu"},
		Status:     model.SandboxStatus{Phase: "Pending"},
	}
	if err := s.Create(ctx, model.KindSandbox, sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	route := &model.IngressRoute{
		ObjectMeta: model.ObjectMeta{Name: "api-route", TenantID: "tnt_1"},
		Spec: model.IngressRouteSpec{
			SandboxID:  sbx.ID,
			Hostname:   "api.example.com",
			PathPrefix: "/v1",
			TargetPort: 8080,
			TLS:        true,
		},
	}
	if err := s.Create(ctx, model.KindIngressRoute, route); err != nil {
		t.Fatalf("create route: %v", err)
	}

	// Sandbox pending -> route Pending with computed URL.
	if err := ctrl.ReconcileIngressRoute(ctx, route.ID); err != nil {
		t.Fatalf("reconcile pending route: %v", err)
	}
	var got model.IngressRoute
	if err := s.Get(ctx, model.KindIngressRoute, route.ID, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if got.Status.Phase != ingress.PhasePending || got.Status.URL != "https://api.example.com/v1" {
		t.Fatalf("unexpected pending route status: %+v", got.Status)
	}

	// Sandbox running with overlay IP -> route Active.
	if _, err := s.UpdateStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, model.SandboxStatus{
		Phase:     "Running",
		Endpoints: model.SandboxEndpoints{OverlayIP: "10.55.0.10"},
	}, "Running"); err != nil {
		t.Fatalf("update sandbox running: %v", err)
	}
	if err := ctrl.ReconcileIngressRoute(ctx, route.ID); err != nil {
		t.Fatalf("reconcile active route: %v", err)
	}
	if err := s.Get(ctx, model.KindIngressRoute, route.ID, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if got.Status.Phase != ingress.PhaseActive {
		t.Fatalf("expected Active, got %q", got.Status.Phase)
	}

	// Sandbox deleted -> orphaned route removed.
	if _, err := s.Delete(ctx, model.KindSandbox, sbx.ID); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}
	if err := ctrl.ReconcileIngressRoute(ctx, route.ID); err != nil {
		t.Fatalf("reconcile orphan route: %v", err)
	}
	if err := s.Get(ctx, model.KindIngressRoute, route.ID, &got); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected orphan route deleted, got err=%v", err)
	}
}

func TestManager_RunsAllSevenControllersGracefully(t *testing.T) {
	s := openTestStore(t)
	mgr := controller.NewManager(s, telemetry.NewComputeMetrics(nil), slog.Default(), controller.ManagerOptions{})
	if got := len(mgr.Controllers()); got != 7 {
		t.Fatalf("expected 7 controllers, got %d", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	if err := mgr.Run(ctx); err != nil {
		t.Fatalf("manager run returned error: %v", err)
	}
}

func TestJobController_ExecSuccessRetryAndTimeout(t *testing.T) {
	t.Run("exec success and sandbox cleanup", func(t *testing.T) {
		ctx := context.Background()
		s := openTestStore(t)
		var execCalls atomic.Int32
		doneCh := make(chan struct{}, 1)
		ctrl := job.New(newTestDeps(s, nil), job.Options{
			ExecFunc: func(_ context.Context, nodeID, sbxID string, cmd []string, _ map[string]string, _ time.Duration) (int, []byte, []byte, error) {
				execCalls.Add(1)
				if nodeID != "nod_1" || len(cmd) != 2 || cmd[0] != "echo" {
					return 2, nil, nil, errors.New("unexpected args")
				}
				select {
				case doneCh <- struct{}{}:
				default:
				}
				return 0, []byte("ok\n"), nil, nil
			},
		})

		j := &model.Job{
			ObjectMeta: model.ObjectMeta{Name: "exec-ok", TenantID: "tnt_1"},
			Spec: model.JobSpec{
				Template: model.SandboxSpec{Runtime: model.RuntimePodman, ImageRef: "alpine"},
				Command:  []string{"echo", "ok"},
			},
		}
		if err := s.Create(ctx, model.KindJob, j); err != nil {
			t.Fatalf("create job: %v", err)
		}
		if err := ctrl.Reconcile(ctx, j.ID); err != nil {
			t.Fatalf("reconcile spawn: %v", err)
		}
		var gotJob model.Job
		if err := s.Get(ctx, model.KindJob, j.ID, &gotJob); err != nil {
			t.Fatalf("get job: %v", err)
		}
		sbxID := gotJob.Status.ActiveSandboxID
		var sbx model.Sandbox
		if err := s.Get(ctx, model.KindSandbox, sbxID, &sbx); err != nil {
			t.Fatalf("get sbx: %v", err)
		}
		rv, err := s.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, &model.SandboxBinding{NodeID: "nod_1", Epoch: 1})
		if err != nil {
			t.Fatalf("bind sbx: %v", err)
		}
		if _, err := s.UpdateStatus(ctx, model.KindSandbox, sbx.ID, rv, model.SandboxStatus{Phase: job.PhaseRunning}, job.PhaseRunning); err != nil {
			t.Fatalf("set sbx running: %v", err)
		}

		// Reconcile triggers async exec; calling twice should deduplicate.
		if err := ctrl.Reconcile(ctx, j.ID); err != nil {
			t.Fatalf("reconcile running 1: %v", err)
		}
		if err := ctrl.Reconcile(ctx, j.ID); err != nil {
			t.Fatalf("reconcile running 2: %v", err)
		}

		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for exec")
		}
		// Wait for sandbox status update from exec goroutine.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := s.Get(ctx, model.KindSandbox, sbxID, &sbx); err == nil && sbx.Status.Phase == job.PhaseSucceeded {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := ctrl.Reconcile(ctx, j.ID); err != nil {
			t.Fatalf("reconcile complete: %v", err)
		}
		if err := s.Get(ctx, model.KindJob, j.ID, &gotJob); err != nil {
			t.Fatalf("get final job: %v", err)
		}
		if gotJob.Status.Phase != job.PhaseSucceeded || gotJob.Status.ExitCode == nil || *gotJob.Status.ExitCode != 0 {
			t.Fatalf("expected Succeeded exit 0, got %+v", gotJob.Status)
		}
		if err := s.Get(ctx, model.KindSandbox, sbxID, &sbx); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ephemeral sandbox deleted, got err=%v", err)
		}
		if execCalls.Load() != 1 {
			t.Fatalf("expected 1 exec call, got %d", execCalls.Load())
		}
	})

	t.Run("failing job retries and captures exit_code", func(t *testing.T) {
		ctx := context.Background()
		s := openTestStore(t)
		var attempts atomic.Int32
		ctrl := job.New(newTestDeps(s, nil), job.Options{
			ExecFunc: func(_ context.Context, _, _ string, _ []string, _ map[string]string, _ time.Duration) (int, []byte, []byte, error) {
				attempts.Add(1)
				return 42, nil, []byte("boom"), nil
			},
		})

		j := &model.Job{
			ObjectMeta: model.ObjectMeta{Name: "exec-fail", TenantID: "tnt_1"},
			Spec: model.JobSpec{
				Template: model.SandboxSpec{Runtime: model.RuntimePodman, ImageRef: "alpine"},
				Command:  []string{"sh", "-c", "exit 42"},
				Retries:  2,
			},
		}
		if err := s.Create(ctx, model.KindJob, j); err != nil {
			t.Fatalf("create job: %v", err)
		}

		for attempt := 1; attempt <= 3; attempt++ {
			if err := ctrl.Reconcile(ctx, j.ID); err != nil {
				t.Fatalf("attempt %d spawn: %v", attempt, err)
			}
			var gotJob model.Job
			if err := s.Get(ctx, model.KindJob, j.ID, &gotJob); err != nil {
				t.Fatalf("get job: %v", err)
			}
			sbxID := gotJob.Status.ActiveSandboxID
			var sbx model.Sandbox
			if err := s.Get(ctx, model.KindSandbox, sbxID, &sbx); err != nil {
				t.Fatalf("get sbx: %v", err)
			}
			rv, _ := s.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, &model.SandboxBinding{NodeID: "nod_1", Epoch: 1})
			_, _ = s.UpdateStatus(ctx, model.KindSandbox, sbx.ID, rv, model.SandboxStatus{Phase: job.PhaseRunning}, job.PhaseRunning)

			if err := ctrl.Reconcile(ctx, j.ID); err != nil {
				t.Fatalf("attempt %d exec: %v", attempt, err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if err := s.Get(ctx, model.KindSandbox, sbxID, &sbx); err == nil && sbx.Status.Phase == job.PhaseFailed {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := ctrl.Reconcile(ctx, j.ID); err != nil {
				t.Fatalf("attempt %d finalize: %v", attempt, err)
			}
		}

		var finalJob model.Job
		if err := s.Get(ctx, model.KindJob, j.ID, &finalJob); err != nil {
			t.Fatalf("get final job: %v", err)
		}
		if finalJob.Status.Phase != job.PhaseFailed || finalJob.Status.Attempts != 3 || finalJob.Status.ExitCode == nil || *finalJob.Status.ExitCode != 42 {
			t.Fatalf("expected Failed after 3 attempts with exit_code=42, got %+v", finalJob.Status)
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 exec calls, got %d", attempts.Load())
		}
	})

	t.Run("timeout_sec enforcement", func(t *testing.T) {
		ctx := context.Background()
		s := openTestStore(t)
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		ctrl := job.New(newTestDeps(s, func() time.Time { return now }), job.Options{})

		j := &model.Job{
			ObjectMeta: model.ObjectMeta{Name: "exec-timeout", TenantID: "tnt_1"},
			Spec: model.JobSpec{
				Template:   model.SandboxSpec{Runtime: model.RuntimePodman, ImageRef: "alpine"},
				Command:    []string{"sleep", "60"},
				TimeoutSec: 5,
			},
		}
		if err := s.Create(ctx, model.KindJob, j); err != nil {
			t.Fatalf("create job: %v", err)
		}
		if err := ctrl.Reconcile(ctx, j.ID); err != nil {
			t.Fatalf("reconcile spawn: %v", err)
		}
		var gotJob model.Job
		if err := s.Get(ctx, model.KindJob, j.ID, &gotJob); err != nil {
			t.Fatalf("get job: %v", err)
		}
		sbxID := gotJob.Status.ActiveSandboxID

		// Advance clock past TimeoutSec and reconcile.
		now = now.Add(6 * time.Second)
		if err := ctrl.Reconcile(ctx, j.ID); err != nil {
			t.Fatalf("reconcile timeout: %v", err)
		}
		if err := s.Get(ctx, model.KindJob, j.ID, &gotJob); err != nil {
			t.Fatalf("get timed out job: %v", err)
		}
		if gotJob.Status.Phase != job.PhaseFailed {
			t.Fatalf("expected Failed on timeout, got %q", gotJob.Status.Phase)
		}
		cond := findCondition(gotJob.Status.Conditions, "Complete")
		if cond == nil || cond.Reason != "TimedOut" {
			t.Fatalf("expected Complete condition with Reason=TimedOut, got %+v", cond)
		}
		if err := s.Get(ctx, model.KindSandbox, sbxID, &model.Sandbox{}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected ephemeral sandbox deleted on timeout, got err=%v", err)
		}
	})
}

func TestManager_SandboxTTLExpiration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := openTestStore(t)

	// Sandbox without finalizer -> should be hard-deleted after TTLSeconds.
	sbxNoFin := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "ttl-no-fin", TenantID: "tnt_1"},
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimePodman,
			DesiredState: model.DesiredStateRunning,
			TTLSeconds:   1,
		},
	}
	if err := s.Create(ctx, model.KindSandbox, sbxNoFin); err != nil {
		t.Fatalf("create sbxNoFin: %v", err)
	}

	// Bound sandbox with finalizer -> should have DeletionTime set after TTLSeconds.
	sbxWithFin := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			Name:       "ttl-with-fin",
			TenantID:   "tnt_1",
			Finalizers: []string{model.FinalizerSandboxCleanup},
		},
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimePodman,
			DesiredState: model.DesiredStateRunning,
			TTLSeconds:   1,
		},
		Binding: &model.SandboxBinding{NodeID: "nod_ttl_1", BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := s.Create(ctx, model.KindSandbox, sbxWithFin); err != nil {
		t.Fatalf("create sbxWithFin: %v", err)
	}

	// Sandbox without TTL -> should remain untouched.
	sbxNoTTL := &model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "ttl-none", TenantID: "tnt_1"},
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimePodman,
			DesiredState: model.DesiredStateRunning,
		},
	}
	if err := s.Create(ctx, model.KindSandbox, sbxNoTTL); err != nil {
		t.Fatalf("create sbxNoTTL: %v", err)
	}

	// Advance manager clock by 2 seconds so TTLSeconds=1 is already expired.
	mgr := controller.NewManager(s, telemetry.NewComputeMetrics(nil), slog.Default(), controller.ManagerOptions{
		Now:              func() time.Time { return time.Now().UTC().Add(2 * time.Second) },
		TTLCheckInterval: 50 * time.Millisecond,
	})

	done := make(chan error, 1)
	go func() {
		done <- mgr.Run(ctx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		errNoFin := s.Get(ctx, model.KindSandbox, sbxNoFin.ID, &model.Sandbox{})
		var gotWithFin model.Sandbox
		errWithFin := s.Get(ctx, model.KindSandbox, sbxWithFin.ID, &gotWithFin)
		if errors.Is(errNoFin, store.ErrNotFound) && errWithFin == nil && gotWithFin.DeletionTime != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	if err := s.Get(ctx, model.KindSandbox, sbxNoFin.ID, &model.Sandbox{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected sbxNoFin to be deleted by TTL sweeper, got err=%v", err)
	}
	var gotWithFin model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, sbxWithFin.ID, &gotWithFin); err != nil {
		t.Fatalf("get sbxWithFin: %v", err)
	}
	if gotWithFin.DeletionTime == nil {
		t.Fatal("expected sbxWithFin to have DeletionTime set by TTL sweeper")
	}
	var gotNoTTL model.Sandbox
	if err := s.Get(ctx, model.KindSandbox, sbxNoTTL.ID, &gotNoTTL); err != nil {
		t.Fatalf("expected sbxNoTTL to remain, got err=%v", err)
	}
	if gotNoTTL.DeletionTime != nil {
		t.Fatal("expected sbxNoTTL not to be marked for deletion")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("manager.Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("manager did not stop after cancel")
	}
}
