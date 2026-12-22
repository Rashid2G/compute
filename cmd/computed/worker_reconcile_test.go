package main

import (
	"context"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
)

func reconcileWorkerSync(t *testing.T, h *masterHarness, workerID string) ReconcileSummary {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Second)
	for {
		sum := h.srv.reconcileWorkerStateDetailed(ctx, workerID, true)
		if sum.SkippedInFlight == 0 {
			return sum
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for in-flight reconcile of worker=%s", workerID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReconcileWorker_AdoptsUntrackedVMs(t *testing.T) {
	h := newMasterHarness(t)
	tok := createTestWorkerToken(t, h, "pool-adopt")
	workDir := t.TempDir()
	wMgr, wStore := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	ctx := context.Background()

	// Seed worker.db with both a Podman sandbox and a Firecracker microVM that master has never seen.
	podmanVM := &db.VM{
		ID:                "web-ctr",
		InternalID:        "ins_podman_adopt_1",
		OwnerID:           "alice",
		Name:              "web-ctr",
		Status:            db.StatusRunning,
		DesiredRunning:    true,
		Runtime:           "podman",
		RuntimeConfigJSON: `{"image":"docker.io/library/nginx:alpine"}`,
		VCPUs:             2,
		MemoryMB:          1024,
		DiskMB:            4096,
		IPAddress:         "10.200.0.15",
		PublicIP:          "10.200.0.15",
		PublicIPEnabled:   true,
		PID:               4242,
		WorkerID:          "nod_host_local",
		PoolID:            "default",
		CreatedAt:         time.Now().UTC().Add(-10 * time.Minute),
	}
	fcVM := &db.VM{
		ID:                "dev-vm",
		InternalID:        "ins_fc_adopt_1",
		OwnerID:           "bob",
		Name:              "dev-vm",
		Status:            db.StatusStopped,
		DesiredRunning:    false,
		Runtime:           "firecracker",
		RuntimeConfigJSON: "{}",
		VCPUs:             4,
		MemoryMB:          4096,
		DiskMB:            10240,
		IPAddress:         "10.200.0.16",
		MACAddress:        "aa:bb:cc:dd:ee:16",
		TAPDevice:         "tap-adopt1",
		RootfsPath:        "/opt/compute-worker/data/vms/ins_fc_adopt_1/rootfs.ext4",
		KernelPath:        "/opt/compute-worker/images/vmlinux",
		DiskPath:          "/opt/compute-worker/data/vms/ins_fc_adopt_1/rootfs.ext4",
		SocketPath:        "/opt/compute-worker/data/vms/ins_fc_adopt_1/fc.sock",
		WorkerID:          "nod_host_local",
		PoolID:            "default",
		CreatedAt:         time.Now().UTC().Add(-20 * time.Minute),
	}
	if err := wStore.SaveVM(ctx, podmanVM); err != nil {
		t.Fatalf("seed podman VM on worker: %v", err)
	}
	if err := wStore.SaveVM(ctx, fcVM); err != nil {
		t.Fatalf("seed firecracker VM on worker: %v", err)
	}

	_, cancel, workerID := connectMasterTestWorker(t, h, "worker-adopt-1", "pool-adopt", tok, wMgr, workDir)
	defer cancel()

	// Ensure deterministic synchronous reconciliation.
	reconcileWorkerSync(t, h, workerID)

	vms, err := h.store.ListVMs(ctx)
	if err != nil {
		t.Fatalf("ListVMs on master: %v", err)
	}
	if len(vms) != 2 {
		t.Fatalf("expected 2 adopted VMs in master DB, got %d: %+v", len(vms), vms)
	}

	byIID := make(map[string]*db.VM, len(vms))
	for _, v := range vms {
		byIID[v.InternalID] = v
	}

	gotPodman := byIID["ins_podman_adopt_1"]
	if gotPodman == nil {
		t.Fatalf("missing adopted podman VM ins_podman_adopt_1")
	}
	if gotPodman.WorkerID != workerID || gotPodman.PoolID != "pool-adopt" {
		t.Fatalf("podman binding mismatch: worker=%q pool=%q (want %q / %q)", gotPodman.WorkerID, gotPodman.PoolID, workerID, "pool-adopt")
	}
	if gotPodman.OwnerID != "alice" || gotPodman.Runtime != "podman" || gotPodman.Status != db.StatusRunning {
		t.Fatalf("podman metadata mismatch: owner=%q runtime=%q status=%q", gotPodman.OwnerID, gotPodman.Runtime, gotPodman.Status)
	}
	if gotPodman.RuntimeConfigJSON != podmanVM.RuntimeConfigJSON || gotPodman.IPAddress != podmanVM.IPAddress ||
		gotPodman.VCPUs != 2 || gotPodman.MemoryMB != 1024 || gotPodman.DiskMB != 4096 || gotPodman.PID != 4242 {
		t.Fatalf("podman fields not preserved: %+v", gotPodman)
	}

	gotFC := byIID["ins_fc_adopt_1"]
	if gotFC == nil {
		t.Fatalf("missing adopted firecracker VM ins_fc_adopt_1")
	}
	if gotFC.WorkerID != workerID || gotFC.PoolID != "pool-adopt" || gotFC.OwnerID != "bob" {
		t.Fatalf("firecracker binding mismatch: %+v", gotFC)
	}
	if gotFC.Runtime != "firecracker" || gotFC.Status != db.StatusStopped || gotFC.VCPUs != 4 || gotFC.MemoryMB != 4096 || gotFC.DiskMB != 10240 {
		t.Fatalf("firecracker fields mismatch: %+v", gotFC)
	}
}

func TestReconcileWorker_RebindsFromOfflineWorker(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	// Seed an offline legacy worker node and two VMs bound to it on master.
	if err := h.store.SaveWorkerNode(ctx, &db.WorkerNode{
		ID:     "nod_old_offline",
		Name:   "worker-old",
		PoolID: "pool-old",
		Status: "offline",
	}); err != nil {
		t.Fatalf("seed offline worker node: %v", err)
	}
	if err := h.store.SaveVM(ctx, &db.VM{
		ID:                "api-ctr",
		InternalID:        "ins_rebind_run_1",
		OwnerID:           "alice",
		Name:              "api-ctr",
		Status:            db.StatusStopped, // stale on master
		DesiredRunning:    true,
		Runtime:           "podman",
		RuntimeConfigJSON: `{"image":"alpine"}`,
		VCPUs:             1,
		MemoryMB:          512,
		DiskMB:            2048,
		IPAddress:         "10.200.0.10",
		WorkerID:          "nod_old_offline",
		PoolID:            "pool-old",
	}); err != nil {
		t.Fatalf("seed running VM on master: %v", err)
	}
	if err := h.store.SaveVM(ctx, &db.VM{
		ID:         "batch-vm",
		InternalID: "ins_rebind_stop_1",
		OwnerID:    "alice",
		Name:       "batch-vm",
		Status:     db.StatusRunning, // stale on master
		Runtime:    "firecracker",
		VCPUs:      2,
		MemoryMB:   2048,
		DiskMB:     8192,
		IPAddress:  "10.200.0.11",
		PID:        999,
		WorkerID:   "nod_old_offline",
		PoolID:     "pool-old",
	}); err != nil {
		t.Fatalf("seed stopped VM on master: %v", err)
	}

	// Rejoin same host as a brand-new worker node ID with updated live VM states in worker.db.
	tok := createTestWorkerToken(t, h, "pool-new")
	workDir := t.TempDir()
	wMgr, wStore := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	if err := wStore.SaveVM(ctx, &db.VM{
		ID:                "api-ctr",
		InternalID:        "ins_rebind_run_1",
		OwnerID:           "alice",
		Name:              "api-ctr",
		Status:            db.StatusRunning,
		DesiredRunning:    true,
		Runtime:           "podman",
		RuntimeConfigJSON: `{"image":"alpine:3.20"}`,
		VCPUs:             2,
		MemoryMB:          1024,
		DiskMB:            4096,
		IPAddress:         "10.200.0.20",
		PublicIP:          "10.200.0.20",
		PID:               5555,
		WorkerID:          "nod_old_offline",
		PoolID:            "pool-old",
	}); err != nil {
		t.Fatalf("seed api-ctr on worker: %v", err)
	}
	if err := wStore.SaveVM(ctx, &db.VM{
		ID:             "batch-vm",
		InternalID:     "ins_rebind_stop_1",
		OwnerID:        "alice",
		Name:           "batch-vm",
		Status:         db.StatusStopped,
		DesiredRunning: false,
		Runtime:        "firecracker",
		VCPUs:          2,
		MemoryMB:       2048,
		DiskMB:         8192,
		IPAddress:      "10.200.0.11",
		PID:            0,
		WorkerID:       "nod_old_offline",
		PoolID:         "pool-old",
	}); err != nil {
		t.Fatalf("seed batch-vm on worker: %v", err)
	}

	_, cancel, newWorkerID := connectMasterTestWorker(t, h, "worker-rejoined", "pool-new", tok, wMgr, workDir)
	defer cancel()

	reconcileWorkerSync(t, h, newWorkerID)

	gotRun, err := h.store.GetVM(ctx, "ins_rebind_run_1")
	if err != nil || gotRun == nil {
		t.Fatalf("get ins_rebind_run_1: %v", err)
	}
	if gotRun.WorkerID != newWorkerID || gotRun.PoolID != "pool-new" {
		t.Fatalf("expected rebound worker=%s pool=pool-new, got worker=%s pool=%s", newWorkerID, gotRun.WorkerID, gotRun.PoolID)
	}
	if gotRun.Status != db.StatusRunning || gotRun.IPAddress != "10.200.0.20" || gotRun.PID != 5555 || gotRun.VCPUs != 2 || gotRun.MemoryMB != 1024 {
		t.Fatalf("expected live fields updated on rebound running VM, got %+v", gotRun)
	}

	gotStop, err := h.store.GetVM(ctx, "ins_rebind_stop_1")
	if err != nil || gotStop == nil {
		t.Fatalf("get ins_rebind_stop_1: %v", err)
	}
	if gotStop.WorkerID != newWorkerID || gotStop.PoolID != "pool-new" {
		t.Fatalf("expected rebound stopped VM worker=%s pool=pool-new, got worker=%s pool=%s", newWorkerID, gotStop.WorkerID, gotStop.PoolID)
	}
	if gotStop.Status != db.StatusStopped || gotStop.PID != 0 {
		t.Fatalf("expected stopped status with PID=0, got status=%s pid=%d", gotStop.Status, gotStop.PID)
	}
}

func TestReconcileWorker_RebindsFromDeletedWorker(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	// Seed VM pointing to a worker node ID that no longer exists in worker_nodes.
	if err := h.store.SaveVM(ctx, &db.VM{
		ID:             "orphan-vm",
		InternalID:     "ins_deleted_node_1",
		OwnerID:        "default",
		Name:           "orphan-vm",
		Status:         db.StatusRunning,
		DesiredRunning: true,
		Runtime:        "firecracker",
		VCPUs:          2,
		MemoryMB:       2048,
		DiskMB:         10240,
		IPAddress:      "10.200.0.30",
		PID:            1234,
		WorkerID:       "nod_deleted_gone",
		PoolID:         "legacy-pool",
	}); err != nil {
		t.Fatalf("seed orphan VM on master: %v", err)
	}

	tok := createTestWorkerToken(t, h, "default")
	workDir := t.TempDir()
	wMgr, wStore := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	if err := wStore.SaveVM(ctx, &db.VM{
		ID:             "orphan-vm",
		InternalID:     "ins_deleted_node_1",
		OwnerID:        "default",
		Name:           "orphan-vm",
		Status:         db.StatusRunning,
		DesiredRunning: true,
		Runtime:        "firecracker",
		VCPUs:          2,
		MemoryMB:       2048,
		DiskMB:         10240,
		IPAddress:      "10.200.0.31",
		PID:            7777,
		WorkerID:       "nod_deleted_gone",
		PoolID:         "legacy-pool",
	}); err != nil {
		t.Fatalf("seed orphan VM on worker: %v", err)
	}

	_, cancel, newWorkerID := connectMasterTestWorker(t, h, "worker-after-delete", "default", tok, wMgr, workDir)
	defer cancel()

	reconcileWorkerSync(t, h, newWorkerID)

	got, err := h.store.GetVM(ctx, "ins_deleted_node_1")
	if err != nil || got == nil {
		t.Fatalf("get ins_deleted_node_1: %v", err)
	}
	if got.WorkerID != newWorkerID {
		t.Fatalf("expected VM rebound to %s after old node deletion, got %s", newWorkerID, got.WorkerID)
	}
	if got.IPAddress != "10.200.0.31" || got.PID != 7777 {
		t.Fatalf("expected live IP/PID updated, got ip=%s pid=%d", got.IPAddress, got.PID)
	}
}

func TestReconcileWorker_DoesNotStealFromConnectedWorker(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	tokA := createTestWorkerToken(t, h, "default")
	workDirA := t.TempDir()
	wMgrA, wStoreA := newTestWorkerVMManager(t, workDirA, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	_, cancelA, workerAID := connectMasterTestWorker(t, h, "worker-a", "default", tokA, wMgrA, workDirA)
	defer cancelA()

	vmA := &db.VM{
		ID:             "shared-app",
		InternalID:     "ins_owned_by_a_1",
		OwnerID:        "alice",
		Name:           "shared-app",
		Status:         db.StatusRunning,
		DesiredRunning: true,
		Runtime:        "podman",
		VCPUs:          2,
		MemoryMB:       1024,
		DiskMB:         4096,
		IPAddress:      "10.200.0.40",
		PID:            1111,
		WorkerID:       workerAID,
		PoolID:         "default",
	}
	vmNameCollision := &db.VM{
		ID:             "dup-name",
		InternalID:     "ins_owned_by_a_2",
		OwnerID:        "bob",
		Name:           "dup-name",
		Status:         db.StatusRunning,
		DesiredRunning: true,
		Runtime:        "firecracker",
		VCPUs:          1,
		MemoryMB:       1024,
		DiskMB:         4096,
		IPAddress:      "10.200.0.41",
		PID:            2222,
		WorkerID:       workerAID,
		PoolID:         "default",
	}
	if err := wStoreA.SaveVM(ctx, vmA); err != nil {
		t.Fatal(err)
	}
	if err := wStoreA.SaveVM(ctx, vmNameCollision); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveVM(ctx, vmA); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SaveVM(ctx, vmNameCollision); err != nil {
		t.Fatal(err)
	}

	// Worker B falsely claims: (1) same InternalID as vmA, and (2) different InternalID with same Owner+Name as vmNameCollision.
	tokB := createTestWorkerToken(t, h, "default")
	workDirB := t.TempDir()
	wMgrB, wStoreB := newTestWorkerVMManager(t, workDirB, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	if err := wStoreB.SaveVM(ctx, &db.VM{
		ID:         "shared-app",
		InternalID: "ins_owned_by_a_1",
		OwnerID:    "alice",
		Name:       "shared-app",
		Status:     db.StatusStopped,
		Runtime:    "podman",
		IPAddress:  "10.200.0.99",
		PID:        0,
		WorkerID:   "nod_host_local",
	}); err != nil {
		t.Fatal(err)
	}
	if err := wStoreB.SaveVM(ctx, &db.VM{
		ID:         "dup-name",
		InternalID: "ins_impostor_b_2",
		OwnerID:    "bob",
		Name:       "dup-name",
		Status:     db.StatusRunning,
		Runtime:    "firecracker",
		IPAddress:  "10.200.0.98",
		PID:        9999,
		WorkerID:   "nod_host_local",
	}); err != nil {
		t.Fatal(err)
	}

	_, cancelB, workerBID := connectMasterTestWorker(t, h, "worker-b", "default", tokB, wMgrB, workDirB)
	defer cancelB()

	reconcileWorkerSync(t, h, workerBID)

	gotA, err := h.store.GetVM(ctx, "ins_owned_by_a_1")
	if err != nil || gotA == nil {
		t.Fatalf("get ins_owned_by_a_1: %v", err)
	}
	if gotA.WorkerID != workerAID || gotA.Status != db.StatusRunning || gotA.IPAddress != "10.200.0.40" || gotA.PID != 1111 {
		t.Fatalf("worker B stole or mutated worker A's VM: %+v", gotA)
	}

	gotA2, err := h.store.GetVM(ctx, "ins_owned_by_a_2")
	if err != nil || gotA2 == nil {
		t.Fatalf("get ins_owned_by_a_2: %v", err)
	}
	if gotA2.WorkerID != workerAID || gotA2.IPAddress != "10.200.0.41" || gotA2.PID != 2222 {
		t.Fatalf("worker B overwrote worker A's VM via owner+name collision: %+v", gotA2)
	}

	if impostor, _ := h.store.GetVM(ctx, "ins_impostor_b_2"); impostor != nil {
		t.Fatalf("impostor VM should not have been adopted: %+v", impostor)
	}
}

func TestReconcileWorker_MarksMissingVMsStopped(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	tok := createTestWorkerToken(t, h, "default")
	workDir := t.TempDir()
	wMgr, _ := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	_, cancel, workerID := connectMasterTestWorker(t, h, "worker-missing", "default", tok, wMgr, workDir)
	defer cancel()

	if err := h.store.SaveVM(ctx, &db.VM{
		ID:             "vanished-vm",
		InternalID:     "ins_vanished_1",
		OwnerID:        "default",
		Name:           "vanished-vm",
		Status:         db.StatusRunning,
		DesiredRunning: true,
		Runtime:        "firecracker",
		PID:            31337,
		WorkerID:       workerID,
		PoolID:         "default",
	}); err != nil {
		t.Fatal(err)
	}

	reconcileWorkerSync(t, h, workerID)

	got, err := h.store.GetVM(ctx, "ins_vanished_1")
	if err != nil || got == nil {
		t.Fatalf("get ins_vanished_1: %v", err)
	}
	if got.Status != db.StatusStopped || got.PID != 0 {
		t.Fatalf("expected vanished VM marked stopped with PID=0, got status=%s pid=%d", got.Status, got.PID)
	}
}

func TestReconcileWorker_RebindMatchesByOwnerAndNameWhenLocalInternalIDMissing(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	if err := h.store.SaveWorkerNode(ctx, &db.WorkerNode{
		ID:     "nod_old_empty_iid",
		Name:   "worker-old-empty",
		PoolID: "pool-1",
		Status: "offline",
	}); err != nil {
		t.Fatal(err)
	}
	// SaveVM assigns an internal_id if empty, so clear it directly to simulate a legacy row.
	if err := h.store.SaveVM(ctx, &db.VM{
		ID:         "legacy-app",
		InternalID: "ins_tmp_legacy_1",
		OwnerID:    "carol",
		Name:       "legacy-app",
		Status:     db.StatusStopped,
		Runtime:    "firecracker",
		WorkerID:   "nod_old_empty_iid",
		PoolID:     "pool-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE vms SET internal_id = '' WHERE id = 'legacy-app' AND owner_id = 'carol'`); err != nil {
		t.Fatalf("clear legacy internal_id: %v", err)
	}

	tok := createTestWorkerToken(t, h, "pool-2")
	workDir := t.TempDir()
	wMgr, wStore := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	if err := wStore.SaveVM(ctx, &db.VM{
		ID:         "legacy-app",
		InternalID: "ins_worker_legacy_1",
		OwnerID:    "carol",
		Name:       "legacy-app",
		Status:     db.StatusRunning,
		Runtime:    "firecracker",
		IPAddress:  "10.200.0.55",
		PID:        8080,
		WorkerID:   "nod_old_empty_iid",
		PoolID:     "pool-1",
	}); err != nil {
		t.Fatal(err)
	}

	_, cancel, newWorkerID := connectMasterTestWorker(t, h, "worker-legacy-rejoin", "pool-2", tok, wMgr, workDir)
	defer cancel()

	reconcileWorkerSync(t, h, newWorkerID)

	got, err := h.store.GetVMByOwner(ctx, "carol", "legacy-app")
	if err != nil || got == nil {
		t.Fatalf("get carol/legacy-app: %v", err)
	}
	if got.WorkerID != newWorkerID || got.PoolID != "pool-2" || got.Status != db.StatusRunning || got.IPAddress != "10.200.0.55" {
		t.Fatalf("expected legacy VM rebound and updated, got %+v", got)
	}
}

func TestReconcileWorker_RespectsCreateGracePeriodForBootingVM(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	tok := createTestWorkerToken(t, h, "default")
	workDir := t.TempDir()
	wMgr, _ := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 8192,
		MaxTotalDiskMB:   50000,
	})
	_, cancel, workerID := connectMasterTestWorker(t, h, "worker-grace", "default", tok, wMgr, workDir)
	defer cancel()

	// Wait for any initial reconnect reconcile to settle.
	reconcileWorkerSync(t, h, workerID)

	if err := h.store.SaveVM(ctx, &db.VM{
		ID:             "booting-vm",
		InternalID:     "ins_booting_grace_1",
		OwnerID:        "default",
		Name:           "booting-vm",
		Status:         db.StatusBooting,
		DesiredRunning: true,
		Runtime:        "firecracker",
		WorkerID:       workerID,
		PoolID:         "default",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Non-forced sweep must not flip a freshly created booting VM to stopped.
	h.srv.reconcileWorkerStateDetailed(ctx, workerID, false)
	got, err := h.store.GetVM(ctx, "ins_booting_grace_1")
	if err != nil || got == nil {
		t.Fatalf("get ins_booting_grace_1: %v", err)
	}
	if got.Status != db.StatusBooting {
		t.Fatalf("expected booting VM preserved during CreateGracePeriod, got %s", got.Status)
	}

	// Forced reconcile must still flip missing booting VM to stopped.
	reconcileWorkerSync(t, h, workerID)
	got, err = h.store.GetVM(ctx, "ins_booting_grace_1")
	if err != nil || got == nil {
		t.Fatalf("get ins_booting_grace_1 after force: %v", err)
	}
	if got.Status != db.StatusStopped || got.PID != 0 {
		t.Fatalf("expected booting VM stopped after forced reconcile, got status=%s pid=%d", got.Status, got.PID)
	}
}
