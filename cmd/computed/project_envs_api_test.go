package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

func newProjectEnvTestHandler(t *testing.T) (*Server, *db.Store, http.Handler) {
	t.Helper()
	store, err := db.NewStore(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.DefaultConfig()
	cfg.Server.Mode = config.ModeMaster
	srv := NewMasterServer(store, cfg)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/project-envs", srv.wrapAuth(srv.handleProjectEnvs))
	mux.HandleFunc("/api/v1/project-envs/", srv.wrapAuth(srv.handleProjectEnvActions))
	mux.Handle("/", srv)
	return srv, store, mux
}

func doProjectEnvJSON(t *testing.T, h http.Handler, method, target string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, target, err)
		}
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestProjectEnv_ResolveReadyCacheHitRebuildDelete(t *testing.T) {
	_, store, h := newProjectEnvTestHandler(t)
	ctx := context.Background()

	// Seed a ready arm64 worker node so empty arch resolves to arm64.
	if err := store.SaveWorkerNode(ctx, &db.WorkerNode{
		ID:     "nod_arm64_1",
		Name:   "arm-worker",
		PoolID: "default",
		Role:   "worker",
		Status: "ready",
		Arch:   "arm64",
	}); err != nil {
		t.Fatalf("SaveWorkerNode: %v", err)
	}

	// 1. Resolve cache miss -> creates building record.
	rec := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/resolve", api.ProjectEnvResolveRequest{
		ProjectName: "demo-app",
		ProjectKey:  "github.com/acme/demo-app",
		EnvHash:     "sha256:envhash1",
		Runtime:     "firecracker",
		SpecJSON:    `{"packages":["go"]}`,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve miss status=%d body=%s", rec.Code, rec.Body.String())
	}
	var missResp api.ProjectEnvResolveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &missResp); err != nil {
		t.Fatalf("decode miss: %v", err)
	}
	if missResp.CacheHit {
		t.Fatalf("expected cache miss, got hit: %+v", missResp)
	}
	if missResp.TargetArch != "arm64" {
		t.Fatalf("expected target_arch=arm64, got %q", missResp.TargetArch)
	}
	if !strings.HasPrefix(missResp.Environment.ID, "penv_") {
		t.Fatalf("expected penv_ id prefix, got %q", missResp.Environment.ID)
	}
	if missResp.Environment.Status != "building" {
		t.Fatalf("expected status=building, got %q", missResp.Environment.Status)
	}
	if !missResp.LeaseAcquired || missResp.LeaseToken == "" || missResp.EphemeralCloneRequired {
		t.Fatalf("expected first-run warm resolve to acquire lease, got %+v", missResp)
	}
	envID := missResp.Environment.ID

	// Release first-run lease before subsequent resolves.
	recFirstRel := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/"+envID+"/release-lease", api.ProjectEnvReleaseLeaseRequest{
		ProjectKey: "github.com/acme/demo-app",
		LeaseToken: missResp.LeaseToken,
	})
	if recFirstRel.Code != http.StatusOK {
		t.Fatalf("first release status=%d body=%s", recFirstRel.Code, recFirstRel.Body.String())
	}

	// Record an older last_used_at so we can verify touch on cache hit.
	oldTime := time.Now().UTC().Add(-2 * time.Hour)
	stored, err := store.GetProjectEnvironment(ctx, "default", envID)
	if err != nil || stored == nil {
		t.Fatalf("GetProjectEnvironment: err=%v env=%v", err, stored)
	}
	stored.LastUsedAt = oldTime
	if err := store.SaveProjectEnvironment(ctx, stored); err != nil {
		t.Fatalf("SaveProjectEnvironment(oldTime): %v", err)
	}

	// 2. Mark ready.
	recReady := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/"+envID+"/ready", api.ProjectEnvReadyRequest{
		ArtifactRef: "oci://local/demo-app:envhash1",
		SizeBytes:   12345678,
	})
	if recReady.Code != http.StatusOK {
		t.Fatalf("ready status=%d body=%s", recReady.Code, recReady.Body.String())
	}
	var readyEnv api.ProjectEnvRecord
	if err := json.Unmarshal(recReady.Body.Bytes(), &readyEnv); err != nil {
		t.Fatalf("decode ready: %v", err)
	}
	if readyEnv.Status != "ready" || readyEnv.ArtifactRef != "oci://local/demo-app:envhash1" || readyEnv.SizeBytes != 12345678 {
		t.Fatalf("unexpected ready env: %+v", readyEnv)
	}

	// 3. Resolve cache hit.
	recHit := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/resolve", api.ProjectEnvResolveRequest{
		ProjectName: "demo-app",
		ProjectKey:  "github.com/acme/demo-app",
		EnvHash:     "sha256:envhash1",
	})
	if recHit.Code != http.StatusOK {
		t.Fatalf("resolve hit status=%d body=%s", recHit.Code, recHit.Body.String())
	}
	var hitResp api.ProjectEnvResolveResponse
	if err := json.Unmarshal(recHit.Body.Bytes(), &hitResp); err != nil {
		t.Fatalf("decode hit: %v", err)
	}
	if !hitResp.CacheHit {
		t.Fatalf("expected cache hit, got %+v", hitResp)
	}
	if hitResp.Environment.ID != envID {
		t.Fatalf("expected same env id %q, got %q", envID, hitResp.Environment.ID)
	}
	lastUsed, err := time.Parse(time.RFC3339, hitResp.Environment.LastUsedAt)
	if err != nil {
		t.Fatalf("parse last_used_at %q: %v", hitResp.Environment.LastUsedAt, err)
	}
	if !lastUsed.After(oldTime.Add(time.Hour)) {
		t.Fatalf("expected last_used_at to be touched past %v, got %v", oldTime, lastUsed)
	}

	// 4. Rebuild resets status to building and clears artifact_ref.
	recRebuild := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/"+envID+"/rebuild", nil)
	if recRebuild.Code != http.StatusOK {
		t.Fatalf("rebuild status=%d body=%s", recRebuild.Code, recRebuild.Body.String())
	}
	var rebuilt api.ProjectEnvRecord
	if err := json.Unmarshal(recRebuild.Body.Bytes(), &rebuilt); err != nil {
		t.Fatalf("decode rebuild: %v", err)
	}
	if rebuilt.Status != "building" || rebuilt.ArtifactRef != "" {
		t.Fatalf("expected building with cleared artifact_ref, got %+v", rebuilt)
	}

	// 5. Upsert via POST /api/v1/project-envs and list via GET.
	recUpsert := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs", api.ProjectEnvRecord{
		ProjectName: "other-app",
		EnvHash:     "sha256:other",
		Runtime:     "qemu",
		Arch:        "amd64",
		Status:      "ready",
		SizeBytes:   4096,
	})
	if recUpsert.Code != http.StatusCreated {
		t.Fatalf("upsert status=%d body=%s", recUpsert.Code, recUpsert.Body.String())
	}

	recList := doProjectEnvJSON(t, h, http.MethodGet, "/api/v1/project-envs", nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", recList.Code, recList.Body.String())
	}
	var listed []api.ProjectEnvRecord
	if err := json.Unmarshal(recList.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 project envs, got %d", len(listed))
	}

	// 6. Delete and confirm 404 on subsequent get.
	recDel := doProjectEnvJSON(t, h, http.MethodDelete, "/api/v1/project-envs/"+envID, nil)
	if recDel.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", recDel.Code, recDel.Body.String())
	}
	recGetMissing := doProjectEnvJSON(t, h, http.MethodGet, "/api/v1/project-envs/"+envID, nil)
	if recGetMissing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d body=%s", recGetMissing.Code, recGetMissing.Body.String())
	}
}

func TestProjectEnv_WarmVMLeaseContentionAndRelease(t *testing.T) {
	_, store, h := newProjectEnvTestHandler(t)
	ctx := context.Background()

	// Seed a warm running VM matching owner="default", project_key="proj-warm", env_hash="sha256:warm1".
	if err := store.SaveVM(ctx, &db.VM{
		ID:         "vm-warm-1",
		Name:       "warm-sandbox",
		OwnerID:    "default",
		Status:     db.StatusRunning,
		VCPUs:      2,
		MemoryMB:   1024,
		DiskMB:     4096,
		ProjectKey: "proj-warm",
		EnvHash:    "sha256:warm1",
	}); err != nil {
		t.Fatalf("SaveVM: %v", err)
	}

	// Seed ready project env for the same hash.
	resolveReq := api.ProjectEnvResolveRequest{
		ProjectName: "warm-app",
		ProjectKey:  "proj-warm",
		EnvHash:     "sha256:warm1",
		Arch:        "amd64",
	}

	// First resolve acquires warm VM lease.
	rec1 := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/resolve", resolveReq)
	if rec1.Code != http.StatusOK {
		t.Fatalf("first resolve status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var resp1 api.ProjectEnvResolveResponse
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if resp1.WarmVMID != "vm-warm-1" || !resp1.LeaseAcquired || resp1.LeaseToken == "" || resp1.EphemeralCloneRequired {
		t.Fatalf("expected lease acquired on vm-warm-1, got %+v", resp1)
	}

	// Second concurrent resolve sees lease contention -> EphemeralCloneRequired: true.
	rec2 := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/resolve", resolveReq)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second resolve status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 api.ProjectEnvResolveResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode resp2: %v", err)
	}
	if !resp2.EphemeralCloneRequired || resp2.LeaseAcquired || resp2.LeaseToken != "" {
		t.Fatalf("expected ephemeral clone required and no lease, got %+v", resp2)
	}

	// Ephemeral lifecycle bypasses warm VM lease.
	ephReq := resolveReq
	ephReq.Lifecycle = "ephemeral"
	recEph := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/resolve", ephReq)
	if recEph.Code != http.StatusOK {
		t.Fatalf("ephemeral resolve status=%d body=%s", recEph.Code, recEph.Body.String())
	}
	var respEph api.ProjectEnvResolveResponse
	if err := json.Unmarshal(recEph.Body.Bytes(), &respEph); err != nil {
		t.Fatalf("decode respEph: %v", err)
	}
	if respEph.LeaseAcquired || respEph.WarmVMID != "" || respEph.EphemeralCloneRequired {
		t.Fatalf("expected ephemeral request to skip warm VM lease, got %+v", respEph)
	}

	// Wrong token must NOT release the lease.
	recBadRel := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/"+resp1.Environment.ID+"/release-lease", api.ProjectEnvReleaseLeaseRequest{
		ProjectKey: "proj-warm",
		LeaseToken: "wrong-token",
	})
	if recBadRel.Code != http.StatusOK {
		t.Fatalf("bad release status=%d body=%s", recBadRel.Code, recBadRel.Body.String())
	}
	var badRel map[string]bool
	_ = json.Unmarshal(recBadRel.Body.Bytes(), &badRel)
	if badRel["released"] {
		t.Fatalf("expected wrong token release=false")
	}

	// Correct token releases the lease.
	recRel := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/"+resp1.Environment.ID+"/release-lease", api.ProjectEnvReleaseLeaseRequest{
		ProjectKey: "proj-warm",
		LeaseToken: resp1.LeaseToken,
	})
	if recRel.Code != http.StatusOK {
		t.Fatalf("release status=%d body=%s", recRel.Code, recRel.Body.String())
	}
	var rel map[string]bool
	_ = json.Unmarshal(recRel.Body.Bytes(), &rel)
	if !rel["released"] {
		t.Fatalf("expected release=true")
	}

	// Third resolve after release acquires the lease again.
	rec3 := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/resolve", resolveReq)
	if rec3.Code != http.StatusOK {
		t.Fatalf("third resolve status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	var resp3 api.ProjectEnvResolveResponse
	if err := json.Unmarshal(rec3.Body.Bytes(), &resp3); err != nil {
		t.Fatalf("decode resp3: %v", err)
	}
	if !resp3.LeaseAcquired || resp3.LeaseToken == "" || resp3.EphemeralCloneRequired {
		t.Fatalf("expected lease re-acquired after release, got %+v", resp3)
	}
}

func TestProjectEnv_PruneLRUAndExistingEnvironmentsUnaffected(t *testing.T) {
	_, store, h := newProjectEnvTestHandler(t)
	ctx := context.Background()

	const giB = int64(1024 * 1024 * 1024)
	now := time.Now().UTC()
	entries := []*db.ProjectEnvironment{
		{
			ID:          "penv_old",
			OwnerID:     "default",
			ProjectName: "old",
			EnvHash:     "h-old",
			Runtime:     "firecracker",
			Arch:        "amd64",
			SizeBytes:   giB,
			Status:      "ready",
			LastUsedAt:  now.Add(-72 * time.Hour),
		},
		{
			ID:          "penv_mid",
			OwnerID:     "default",
			ProjectName: "mid",
			EnvHash:     "h-mid",
			Runtime:     "firecracker",
			Arch:        "amd64",
			SizeBytes:   giB,
			Status:      "ready",
			LastUsedAt:  now.Add(-2 * time.Hour),
		},
		{
			ID:          "penv_new",
			OwnerID:     "default",
			ProjectName: "new",
			EnvHash:     "h-new",
			Runtime:     "firecracker",
			Arch:        "amd64",
			SizeBytes:   giB,
			Status:      "ready",
			LastUsedAt:  now.Add(-5 * time.Minute),
		},
	}
	for _, e := range entries {
		if err := store.SaveProjectEnvironment(ctx, e); err != nil {
			t.Fatalf("SaveProjectEnvironment(%s): %v", e.ID, err)
		}
	}

	// Prune entries older than 48h and cap total cache size at 1.5 GiB -> evicts penv_old (TTL) and penv_mid (LRU).
	recPrune := doProjectEnvJSON(t, h, http.MethodPost, "/api/v1/project-envs/prune", api.ProjectEnvPruneRequest{
		MaxCacheGB: 1.5,
		TTLHours:   48,
	})
	if recPrune.Code != http.StatusOK {
		t.Fatalf("prune status=%d body=%s", recPrune.Code, recPrune.Body.String())
	}
	var pruneResp api.ProjectEnvPruneResponse
	if err := json.Unmarshal(recPrune.Body.Bytes(), &pruneResp); err != nil {
		t.Fatalf("decode prune: %v", err)
	}
	if pruneResp.PrunedCount != 2 {
		t.Fatalf("expected pruned_count=2, got %+v", pruneResp)
	}
	if pruneResp.FreedBytes != 2*giB {
		t.Fatalf("expected freed_bytes=%d, got %d", 2*giB, pruneResp.FreedBytes)
	}
	if len(pruneResp.PrunedIDs) != 2 || pruneResp.PrunedIDs[0] != "penv_old" || pruneResp.PrunedIDs[1] != "penv_mid" {
		t.Fatalf("unexpected pruned_ids: %v", pruneResp.PrunedIDs)
	}

	// Confirm only penv_new remains.
	recList := doProjectEnvJSON(t, h, http.MethodGet, "/api/v1/project-envs", nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", recList.Code, recList.Body.String())
	}
	var remaining []api.ProjectEnvRecord
	if err := json.Unmarshal(recList.Body.Bytes(), &remaining); err != nil {
		t.Fatalf("decode remaining: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != "penv_new" {
		t.Fatalf("expected only penv_new remaining, got %+v", remaining)
	}

	// Verify existing /api/v1/environments endpoint is completely unaffected.
	recLegacy := doProjectEnvJSON(t, h, http.MethodGet, "/api/v1/environments", nil)
	if recLegacy.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/environments status=%d body=%s", recLegacy.Code, recLegacy.Body.String())
	}
	var profiles []db.EnvironmentProfile
	if err := json.Unmarshal(recLegacy.Body.Bytes(), &profiles); err != nil {
		t.Fatalf("decode legacy /api/v1/environments: %v", err)
	}
	if len(profiles) == 0 || profiles[0].Name != "base" {
		t.Fatalf("expected default base environment profile from /api/v1/environments, got %+v", profiles)
	}
}
