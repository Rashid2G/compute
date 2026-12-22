package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
)

func createTestWorkerToken(t *testing.T, h *masterHarness, poolID string) string {
	t.Helper()
	tokResp, tokBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/worker-tokens", api.WorkerTokenCreateRequest{
		Name:   "test-token",
		PoolID: poolID,
	})
	if tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/worker-tokens failed: %d %s", tokResp.StatusCode, string(tokBody))
	}
	var tok api.WorkerTokenResponse
	if err := json.Unmarshal(tokBody, &tok); err != nil {
		t.Fatal(err)
	}
	return tok.Token
}

func TestWorkerCordonUncordonByNameAndID(t *testing.T) {
	h := newMasterHarness(t)
	tok := createTestWorkerToken(t, h, "default")
	workDir := t.TempDir()
	wMgr, _ := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    4,
		MaxTotalMemoryMB: 2048,
		MaxTotalDiskMB:   36560,
	})
	const workerName = "worker-e2e-1"
	wc, cancel, workerID := connectMasterTestWorker(t, h, workerName, "default", tok, wMgr, workDir)
	defer cancel()

	// Also verify the distinct-ID case (invite-enrolled workers have ID="nod_..." != Name="worker-...").
	const distinctID = "nod_e2e_distinct_1"
	const distinctName = "worker-distinct-name"
	distinctTok := createTestWorkerToken(t, h, "default")
	distinctCtx, distinctCancel := context.WithCancel(context.Background())
	defer distinctCancel()
	distinctWC := &worker.Client{
		Config: worker.Config{
			ControlPlaneURL: h.ts.URL,
			WorkerID:        distinctID,
			Name:            distinctName,
			Token:           distinctTok,
			PoolID:          "default",
			MaxVCPUs:        4,
			MaxMemoryMB:     2048,
			MaxDiskMB:       36560,
			HealthListen:    "-",
		},
		VMManager:  wMgr,
		Supervisor: worker.NewLocalSandboxSupervisor(workDir),
	}
	go func() {
		_ = distinctWC.Run(distinctCtx)
	}()
	distinctDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(distinctDeadline) {
		if n, _ := h.store.GetWorkerNode(context.Background(), distinctID); n != nil && n.Status == "ready" {
			if _, ok := h.srv.workers.Get(distinctID); ok {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	distinctRW, ok := h.srv.workers.Get(distinctID)
	if !ok || distinctRW == nil {
		t.Fatalf("distinct worker %s (%s) did not connect in time", distinctID, distinctName)
	}

	// Cordon & uncordon distinct worker by NAME.
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+distinctName+"/cordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("cordon distinct worker by name failed: %d %s", r.StatusCode, string(b))
	}
	if n, _ := h.store.GetWorkerNode(context.Background(), distinctID); n == nil || n.Status != "cordoned" {
		t.Fatalf("expected distinct DB status cordoned, got %+v", n)
	}
	if _, st, _, _, _ := distinctRW.SnapshotState(); st != "cordoned" {
		t.Fatalf("expected distinct live status cordoned, got %q", st)
	}
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+distinctName+"/uncordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("uncordon distinct worker by name failed: %d %s", r.StatusCode, string(b))
	} else {
		var res map[string]string
		if err := json.Unmarshal(b, &res); err != nil {
			t.Fatalf("decode distinct uncordon response: %v", err)
		}
		if res["status"] != "ready" {
			t.Fatalf("expected distinct uncordon status ready, got %q (body=%s)", res["status"], string(b))
		}
	}
	if n, _ := h.store.GetWorkerNode(context.Background(), distinctID); n == nil || n.Status != "ready" {
		t.Fatalf("expected distinct DB status ready after uncordon by name, got %+v", n)
	}
	if _, st, _, _, _ := distinctRW.SnapshotState(); st != "ready" {
		t.Fatalf("expected distinct live status ready after uncordon by name, got %q", st)
	}

	// Cordon by name.
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerName+"/cordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("cordon by name failed: %d %s", r.StatusCode, string(b))
	}
	if n, _ := h.store.GetWorkerNode(context.Background(), workerID); n == nil || n.Status != "cordoned" {
		t.Fatalf("expected DB worker status cordoned after cordon by name, got %+v", n)
	}
	if rw, _ := h.srv.workers.Get(workerID); rw == nil {
		t.Fatalf("expected worker still connected while cordoned")
	} else if _, st, _, _, _ := rw.SnapshotState(); st != "cordoned" {
		t.Fatalf("expected live registry status cordoned, got %q", st)
	}

	// Uncordon by name on connected worker MUST restore status to ready (not offline).
	r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerName+"/uncordon", nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("uncordon by name failed: %d %s", r.StatusCode, string(b))
	}
	var res map[string]string
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("decode uncordon response: %v", err)
	}
	if res["status"] != "ready" {
		t.Fatalf("expected uncordon response status %q, got %q", "ready", res["status"])
	}
	if n, _ := h.store.GetWorkerNode(context.Background(), workerID); n == nil || n.Status != "ready" {
		t.Fatalf("expected DB worker status ready after uncordon by name, got %+v", n)
	}
	if rw, _ := h.srv.workers.Get(workerID); rw == nil {
		t.Fatalf("expected worker still connected after uncordon")
	} else if _, st, _, _, _ := rw.SnapshotState(); st != "ready" {
		t.Fatalf("expected live registry status ready, got %q", st)
	}

	// Drain by name and uncordon by name clears draining flag on live worker.
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerName+"/drain", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("drain by name failed: %d %s", r.StatusCode, string(b))
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !wc.Draining() {
		time.Sleep(15 * time.Millisecond)
	}
	if !wc.Draining() {
		t.Fatalf("expected worker client draining flag set after drain by name")
	}
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerName+"/uncordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("uncordon after drain by name failed: %d %s", r.StatusCode, string(b))
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && wc.Draining() {
		time.Sleep(15 * time.Millisecond)
	}
	if wc.Draining() {
		t.Fatalf("expected worker client draining flag cleared after uncordon by name")
	}
}

func TestWorkerUncordonDisconnectedSetsOffline(t *testing.T) {
	h := newMasterHarness(t)
	ctx := context.Background()

	node := &db.WorkerNode{
		ID:     "nod_disconnected_1",
		Name:   "worker-offline-1",
		PoolID: "default",
		Status: "cordoned",
	}
	if err := h.store.SaveWorkerNode(ctx, node); err != nil {
		t.Fatalf("save disconnected node: %v", err)
	}

	r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/worker-offline-1/uncordon", nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("uncordon disconnected failed: %d %s", r.StatusCode, string(b))
	}
	var res map[string]string
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("decode uncordon response: %v", err)
	}
	if res["status"] != "offline" {
		t.Fatalf("expected offline status for disconnected worker, got %q", res["status"])
	}
	if got, _ := h.store.GetWorkerNode(ctx, node.ID); got == nil || got.Status != "offline" {
		t.Fatalf("expected DB worker status offline, got %+v", got)
	}
}

func TestRemoteVMCreateDefaultDiskSizeFits36GBWorker(t *testing.T) {
	h := newMasterHarness(t)
	tok := createTestWorkerToken(t, h, "default")
	workDir := t.TempDir()
	wMgr, _ := newTestWorkerVMManager(t, workDir, config.ResourceLimits{
		MaxTotalVCPUs:    4,
		MaxTotalMemoryMB: 4096,
		MaxTotalDiskMB:   36560,
	})
	wCtx, wCancel := context.WithCancel(context.Background())
	defer wCancel()
	wc := &worker.Client{
		Config: worker.Config{
			ControlPlaneURL: h.ts.URL,
			Name:            "worker-disk-e2e",
			Token:           tok,
			PoolID:          "default",
			MaxVCPUs:        4,
			MaxMemoryMB:     4096,
			MaxDiskMB:       36560,
			HealthListen:    "-",
		},
		VMManager:  wMgr,
		Supervisor: worker.NewLocalSandboxSupervisor(workDir),
	}
	go func() {
		_ = wc.Run(wCtx)
	}()

	var workerID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		nodes, _ := h.store.ListWorkerNodes(context.Background())
		for _, n := range nodes {
			if n.Name == "worker-disk-e2e" && h.srv.workers != nil {
				if _, ok := h.srv.workers.Get(n.ID); ok && n.Status == "ready" {
					workerID = n.ID
					break
				}
			}
		}
		if workerID != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if workerID == "" {
		t.Fatalf("worker did not connect in time")
	}

	// Create two VMs with unspecified disk size on the 36560 MB worker.
	for _, vmName := range []string{"fc-e2e-1", "fc-e2e-2"} {
		r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/vms", map[string]any{
			"name":      vmName,
			"vcpus":     1,
			"memory_mb": 512,
			"start":     false,
		})
		if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusOK {
			t.Fatalf("create %s failed: %d %s", vmName, r.StatusCode, string(b))
		}
		var created db.VM
		if err := json.Unmarshal(b, &created); err != nil {
			t.Fatalf("decode %s response: %v (%s)", vmName, err, string(b))
		}
		if created.DiskMB != config.DiskSize10GB {
			t.Fatalf("expected %s DiskMB=%d (10 GB), got %d", vmName, config.DiskSize10GB, created.DiskMB)
		}
		stored, err := h.store.GetVM(context.Background(), created.ID)
		if err != nil || stored == nil {
			t.Fatalf("master DB lookup for %s failed: %v", vmName, err)
		}
		if stored.DiskMB != config.DiskSize10GB {
			t.Fatalf("expected master DB %s DiskMB=%d, got %d", vmName, config.DiskSize10GB, stored.DiskMB)
		}
	}
}

func newTestWorkerVMManager(t *testing.T, workDir string, limits config.ResourceLimits) (*vm.Manager, *db.Store) {
	t.Helper()
	wStore, err := db.NewStore(filepath.Join(workDir, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wStore.Close() })
	imagesDir := filepath.Join(workDir, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kernel := filepath.Join(imagesDir, "vmlinux")
	rootfs := filepath.Join(imagesDir, "ubuntu-24.04.ext4")
	if err := os.WriteFile(kernel, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootfs, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(workDir, "vms"),
		DefaultKernel: "vmlinux",
		DefaultRootfs: "ubuntu-24.04.ext4",
		AvailableImages: []storage.ImageProfile{
			{Name: "ubuntu-24", Kernel: "vmlinux", Rootfs: "ubuntu-24.04.ext4"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := vm.Config{
		ManagedByControlPlane: true,
		Defaults: config.DefaultsConfig{
			VCPUs:      1,
			MemoryMB:   2048,
			DiskSizeMB: config.DefaultDiskSizeMB,
			Image:      "ubuntu-24",
		},
		Resources: limits,
	}
	netMgr, err := network.NewManager(network.Config{
		BridgeName: "br-test-e2e",
		SubnetCIDR: "172.16.99.0/24",
		GatewayIP:  "172.16.99.1",
	}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}
	return vm.NewManager(cfg, wStore, netMgr, storMgr), wStore
}
