package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
)

type masterHarness struct {
	srv   *Server
	ts    *httptest.Server
	store *db.Store
	root  string
}

func newMasterHarness(t *testing.T) *masterHarness {
	t.Helper()
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "state.db")
	store, err := db.NewStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	policy := db.DefaultSchedulingPolicy()
	policy.HostReservedDiskMB = 0
	policy.HostReservedMemoryMB = 0
	policy.HostReservedVCPUs = 0
	if err := store.SaveSchedulingPolicy(context.Background(), policy); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	cfg.Server.DBPath = dbPath
	cfg.ConfigPath = filepath.Join(root, "daemon.json")
	cfg.Jobs.LocalExecution = false
	cfg.Resources.MinFreeDiskSpaceMB = 0

	srv := NewMasterServer(store, cfg)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	return &masterHarness{
		srv:   srv,
		ts:    ts,
		store: store,
		root:  root,
	}
}

func connectMasterTestWorker(t *testing.T, h *masterHarness, name, poolID, token string, wMgr *vm.Manager, workDir string) (*worker.Client, context.CancelFunc, string) {
	t.Helper()
	wCtx, wCancel := context.WithCancel(context.Background())
	t.Cleanup(wCancel)

	wc := &worker.Client{
		Config: worker.Config{
			ControlPlaneURL: h.ts.URL,
			Name:            name,
			Token:           token,
			PoolID:          poolID,
			MaxVCPUs:        4,
			MaxMemoryMB:     2048,
			MaxDiskMB:       10000,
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
			if n.Name == name && h.srv.workers != nil {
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
		t.Fatalf("worker %s failed to enroll and reach ready state", name)
	}
	return wc, wCancel, workerID
}

func TestMasterServer_EndpointsAndLocalGuards(t *testing.T) {
	h := newMasterHarness(t)

	// 1. /api/v1/health reports mode=master
	resp, body := doJSONRequest(t, http.MethodGet, h.ts.URL+"/api/v1/health", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health status=%d body=%s", resp.StatusCode, string(body))
	}
	var health map[string]string
	if err := json.Unmarshal(body, &health); err != nil {
		t.Fatal(err)
	}
	if health["mode"] != config.ModeMaster {
		t.Fatalf("expected health mode=%q, got %+v", config.ModeMaster, health)
	}

	// 2. /api/v1/version reports mode=master
	vResp, vBody := doJSONRequest(t, http.MethodGet, h.ts.URL+"/api/v1/version", nil)
	if vResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/version status=%d body=%s", vResp.StatusCode, string(vBody))
	}
	var verPayload map[string]any
	if err := json.Unmarshal(vBody, &verPayload); err != nil {
		t.Fatal(err)
	}
	if verPayload["mode"] != config.ModeMaster {
		t.Fatalf("expected version mode=%q, got %+v", config.ModeMaster, verPayload)
	}

	// 3. /api/v1/config exposes server.mode=master
	cResp, cBody := doJSONRequest(t, http.MethodGet, h.ts.URL+"/api/v1/config", nil)
	if cResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/config status=%d body=%s", cResp.StatusCode, string(cBody))
	}
	var cfgPayload config.GlobalConfig
	if err := json.Unmarshal(cBody, &cfgPayload); err != nil {
		t.Fatal(err)
	}
	if cfgPayload.Server.Mode != config.ModeMaster {
		t.Fatalf("expected /api/v1/config server.mode=%q, got %q", config.ModeMaster, cfgPayload.Server.Mode)
	}

	// 4. /api/v1/ready succeeds cleanly with warning worker check when 0 workers enrolled
	rResp, rBody := doJSONRequest(t, http.MethodGet, h.ts.URL+"/api/v1/ready", nil)
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/ready status=%d body=%s", rResp.StatusCode, string(rBody))
	}
	var rep doctor.Report
	if err := json.Unmarshal(rBody, &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.OK {
		t.Fatalf("expected master readiness report OK=true without local KVM checks, got %+v", rep)
	}
	var workersCheck *doctor.Check
	for i := range rep.Checks {
		if rep.Checks[i].Name == "workers" {
			workersCheck = &rep.Checks[i]
			break
		}
	}
	if workersCheck == nil || workersCheck.OK || workersCheck.Severity != doctor.Warning {
		t.Fatalf("expected failing warning workers check when 0 workers enrolled, got %+v", workersCheck)
	}

	// 5. nod_host_local is omitted in master mode
	wResp, wBody := doJSONRequest(t, http.MethodGet, h.ts.URL+"/api/v1/workers", nil)
	if wResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/workers status=%d", wResp.StatusCode)
	}
	var workers []*db.WorkerNode
	if err := json.Unmarshal(wBody, &workers); err != nil {
		t.Fatal(err)
	}
	for _, wn := range workers {
		if wn.ID == "nod_host_local" {
			t.Fatalf("did not expect nod_host_local in master mode workers list: %+v", wn)
		}
	}

	// 6. Creating a VM with 0 workers returns 503 Service Unavailable
	vmResp, vmBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/vms", map[string]any{
		"name":      "no-worker-vm",
		"vcpus":     1,
		"memory_mb": 256,
		"disk_mb":   512,
	})
	if vmResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when creating VM with 0 workers, got %d (%s)", vmResp.StatusCode, string(vmBody))
	}

	// 7. Local-only endpoints return 501 without panicking when vmMgr == nil
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPost, "/api/v1/volumes", map[string]any{"name": "vol1", "size_gb": 1}},
		{http.MethodPost, "/api/v1/images", map[string]any{"name": "img1", "base_image": "ubuntu-24"}},
		{http.MethodPost, "/api/v1/network/prune", map[string]any{}},
	} {
		resp, b := doJSONRequest(t, tc.method, h.ts.URL+tc.path, tc.body)
		if resp.StatusCode != http.StatusNotImplemented {
			t.Fatalf("%s %s expected 501 in master mode, got %d (%s)", tc.method, tc.path, resp.StatusCode, string(b))
		}
	}
}

func TestMasterServer_RemoteWorkerLifecycleAndAuditRedaction(t *testing.T) {
	h := newMasterHarness(t)

	// 1. Mint worker token and verify audit redaction (raw token never logged)
	tokResp, tokBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/worker-tokens", api.WorkerTokenCreateRequest{
		Name:   "worker-master-1",
		PoolID: "default",
	})
	if tokResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/worker-tokens failed: %d %s", tokResp.StatusCode, string(tokBody))
	}
	var tok api.WorkerTokenResponse
	if err := json.Unmarshal(tokBody, &tok); err != nil {
		t.Fatal(err)
	}
	if tok.Token == "" {
		t.Fatal("expected non-empty enrollment token")
	}

	events, err := h.store.ListAuditEvents(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	foundTokenEvt := false
	for _, evt := range events {
		if strings.Contains(evt.Payload, tok.Token) {
			t.Fatalf("audit event %s leaked raw worker token!", evt.Event)
		}
		if evt.Event == "worker_token.created" {
			foundTokenEvt = true
			if !strings.Contains(evt.Payload, "token_prefix") {
				t.Fatalf("expected token_prefix in worker_token.created payload, got %s", evt.Payload)
			}
		}
	}
	if !foundTokenEvt {
		t.Fatalf("expected worker_token.created audit event")
	}

	// 2. Connect real worker client backed by isolated worker VMManager
	wRoot := t.TempDir()
	wMgr, wStore := newM2VMManager(t, wRoot, config.ResourceLimits{
		MaxTotalVCPUs:      4,
		MaxTotalMemoryMB:   2048,
		MaxTotalDiskMB:     10000,
		MinFreeDiskSpaceMB: 0,
	}, "192.168.71.0/24")
	t.Cleanup(func() { _ = wStore.Close() })

	wWorkDir := t.TempDir()
	wc, wCancel, workerID := connectMasterTestWorker(t, h, "worker-master-1", "default", tok.Token, wMgr, wWorkDir)

	// 3. /api/v1/ready now reports workers check OK
	rResp, rBody := doJSONRequest(t, http.MethodGet, h.ts.URL+"/api/v1/ready", nil)
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/ready status=%d body=%s", rResp.StatusCode, string(rBody))
	}
	var rep doctor.Report
	_ = json.Unmarshal(rBody, &rep)
	var workersOK bool
	for _, chk := range rep.Checks {
		if chk.Name == "workers" {
			workersOK = chk.OK
		}
	}
	if !workersOK {
		t.Fatalf("expected ready workers check to pass after worker enrollment, got %+v", rep.Checks)
	}

	// 4. Create remote VM with auto_start=true -> single boot, stored cleanly, master SSH key generated
	createResp, createBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/vms", map[string]any{
		"name":       "master-remote-vm",
		"vcpus":      1,
		"memory_mb":  256,
		"disk_mb":    512,
		"auto_start": true,
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/vms failed: %d %s", createResp.StatusCode, string(createBody))
	}
	var createdVM db.VM
	if err := json.Unmarshal(createBody, &createdVM); err != nil {
		t.Fatal(err)
	}
	if createdVM.WorkerID != workerID || createdVM.Status != db.StatusRunning {
		t.Fatalf("expected running VM on %s, got worker=%s status=%s", workerID, createdVM.WorkerID, createdVM.Status)
	}
	if workerCopy, _ := wMgr.GetVM(context.Background(), createdVM.ID); workerCopy == nil || workerCopy.Status != db.StatusRunning {
		t.Fatalf("expected worker VM copy running, got %+v", workerCopy)
	}
	if _, err := os.Stat(filepath.Join(h.root, "data", "ssh", "id_ed25519")); err != nil {
		t.Fatalf("expected master SSH private key in <db_dir>/ssh/id_ed25519: %v", err)
	}

	// 5. Clone remote VM via master API
	cloneResp, cloneBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/vms/"+createdVM.ID+"/clone", map[string]any{
		"name":       "master-remote-clone",
		"auto_start": true,
	})
	if cloneResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /clone failed: %d %s", cloneResp.StatusCode, string(cloneBody))
	}
	var clonedVM db.VM
	_ = json.Unmarshal(cloneBody, &clonedVM)
	if clonedVM.WorkerID != workerID || clonedVM.Status != db.StatusRunning {
		t.Fatalf("expected cloned VM running on %s, got worker=%s status=%s", workerID, clonedVM.WorkerID, clonedVM.Status)
	}

	// 6. Patch remote VM config via master API (vm.update_config)
	patchResp, patchBody := doJSONRequest(t, http.MethodPatch, h.ts.URL+"/api/v1/vms/"+createdVM.ID, map[string]any{
		"protected":   true,
		"description": "patched via master",
	})
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/v1/vms/%s failed: %d %s", createdVM.ID, patchResp.StatusCode, string(patchBody))
	}
	if wVM, _ := wMgr.GetVM(context.Background(), createdVM.ID); wVM == nil || !wVM.Protected || wVM.Description != "patched via master" {
		t.Fatalf("expected worker VM updated via vm.update_config, got %+v", wVM)
	}

	// 7. Cordon / uncordon / drain state sync between DB, registry, and worker
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerID+"/cordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("cordon failed: %d %s", r.StatusCode, string(b))
	}
	if n, _ := h.store.GetWorkerNode(context.Background(), workerID); n == nil || n.Status != "cordoned" {
		t.Fatalf("expected DB worker status cordoned, got %+v", n)
	}
	if rw, _ := h.srv.workers.Get(workerID); rw == nil {
		t.Fatalf("expected worker still registered while cordoned")
	} else {
		_, st, _, _, _ := rw.SnapshotState()
		if st != "cordoned" {
			t.Fatalf("expected live registry status cordoned, got %q", st)
		}
	}

	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerID+"/uncordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("uncordon failed: %d %s", r.StatusCode, string(b))
	}
	if n, _ := h.store.GetWorkerNode(context.Background(), workerID); n == nil || n.Status != "ready" {
		t.Fatalf("expected DB worker status ready after uncordon, got %+v", n)
	}

	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerID+"/drain", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("drain failed: %d %s", r.StatusCode, string(b))
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !wc.Draining() {
		time.Sleep(15 * time.Millisecond)
	}
	if !wc.Draining() {
		t.Fatalf("expected worker client to enter draining mode after drain POST")
	}
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/workers/"+workerID+"/uncordon", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("uncordon after drain failed: %d %s", r.StatusCode, string(b))
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && wc.Draining() {
		time.Sleep(15 * time.Millisecond)
	}
	if wc.Draining() {
		t.Fatalf("expected worker client draining flag cleared after uncordon")
	}

	// 8. Job cancellation dispatches worker.cancel to remote worker
	jobResp, jobBody := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/jobs", map[string]any{
		"type":     "command",
		"pool_id":  "default",
		"priority": 10,
		"spec": map[string]any{
			"image_id":     "ubuntu-24",
			"architecture": "amd64",
			"vcpus":        1,
			"memory_mb":    256,
			"command":      []string{"sh", "-c", "sleep 30"},
		},
	})
	if jobResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/jobs failed: %d %s", jobResp.StatusCode, string(jobBody))
	}
	var job db.Job
	_ = json.Unmarshal(jobBody, &job)
	var assigned bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		j, _ := h.store.GetJob(context.Background(), job.ID)
		if j != nil && j.State == "running" && j.WorkerID == workerID {
			assigned = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !assigned {
		t.Fatalf("job %s did not transition to running on worker %s", job.ID, workerID)
	}
	if r, b := doJSONRequest(t, http.MethodPost, h.ts.URL+"/api/v1/jobs/"+job.ID+"/cancel", nil); r.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/jobs/%s/cancel failed: %d %s", job.ID, r.StatusCode, string(b))
	}
	if j, _ := h.store.GetJob(context.Background(), job.ID); j == nil || j.State != "canceled" {
		t.Fatalf("expected canceled job state, got %+v", j)
	}

	// 9. Disconnect marks worker offline; reconnect reconciles drift via vm.list
	wCancel()
	var wentOffline bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		n, _ := h.store.GetWorkerNode(context.Background(), workerID)
		if n != nil && n.Status == "offline" {
			wentOffline = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !wentOffline {
		t.Fatalf("expected worker %s to be marked offline on disconnect", workerID)
	}

	// Introduce drift on the worker while disconnected: stop clonedVM locally on the worker.
	if err := wMgr.StopVM(context.Background(), clonedVM.ID); err != nil {
		t.Fatalf("worker StopVM drift setup failed: %v", err)
	}

	// Reconnect using same worker name and token; reconnect triggers vm.list reconciliation.
	_, w2Cancel, reconnectedID := connectMasterTestWorker(t, h, "worker-master-1", "default", tok.Token, wMgr, wWorkDir)
	defer w2Cancel()
	if reconnectedID != workerID {
		t.Fatalf("expected reconnected worker to preserve ID %s, got %s", workerID, reconnectedID)
	}
	var reconciled bool
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		v, _ := h.store.GetVM(context.Background(), clonedVM.ID)
		if v != nil && v.Status == db.StatusStopped {
			reconciled = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !reconciled {
		v, _ := h.store.GetVM(context.Background(), clonedVM.ID)
		t.Fatalf("expected reconnect vm.list reconciliation to sync %s to stopped, got %+v", clonedVM.ID, v)
	}
}
