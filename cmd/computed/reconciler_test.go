package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
)

func newReconcilerTestServer(t *testing.T, cfg ReconcilerConfig) (*Server, *db.Store) {
	t.Helper()
	st, err := db.NewStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewMasterServer(st, config.DefaultConfig())
	srv.reconciler = newWorkerReconciler(cfg)
	return srv, st
}

func TestReconcilerHandlesDeletedAndOfflineWorkerVMs(t *testing.T) {
	cfg := DefaultReconcilerConfig()
	cfg.OfflineVMGrace = 2 * time.Minute
	cfg.CreateGracePeriod = 1 * time.Minute
	srv, st := newReconcilerTestServer(t, cfg)
	ctx := context.Background()

	now := time.Now().UTC()
	recentHB := now.Add(-30 * time.Second)
	oldHB := now.Add(-10 * time.Minute)

	// Worker 1: recently went offline (within grace period) -> VMs stay running.
	if err := st.SaveWorkerNode(ctx, &db.WorkerNode{
		ID:            "wrk-recent",
		Name:          "wrk-recent",
		PoolID:        "default",
		Status:        "offline",
		LastHeartbeat: &recentHB,
		CreatedAt:     now.Add(-1 * time.Hour),
		UpdatedAt:     recentHB,
	}); err != nil {
		t.Fatalf("save recent worker: %v", err)
	}

	// Worker 2: offline well past grace -> active VMs (running + booting) become stopped, DesiredRunning preserved.
	if err := st.SaveWorkerNode(ctx, &db.WorkerNode{
		ID:            "wrk-old",
		Name:          "wrk-old",
		PoolID:        "default",
		Status:        "offline",
		LastHeartbeat: &oldHB,
		CreatedAt:     now.Add(-1 * time.Hour),
		UpdatedAt:     oldHB,
	}); err != nil {
		t.Fatalf("save old worker: %v", err)
	}

	seedVM := func(id, workerID string, status db.VMStatus, desired bool) {
		if err := st.SaveVM(ctx, &db.VM{
			ID:             id,
			InternalID:     "int-" + id,
			Name:           id,
			OwnerID:        "default",
			WorkerID:       workerID,
			PoolID:         "default",
			Status:         status,
			DesiredRunning: desired,
			PID:            1234,
			CreatedAt:      now.Add(-1 * time.Hour),
			UpdatedAt:      now.Add(-10 * time.Minute),
		}); err != nil {
			t.Fatalf("save vm %s: %v", id, err)
		}
	}

	seedVM("vm-recent", "wrk-recent", db.StatusRunning, true)
	seedVM("vm-old-run", "wrk-old", db.StatusRunning, true)
	seedVM("vm-old-boot", "wrk-old", db.StatusBooting, true)
	seedVM("vm-deleted", "wrk-gone", db.StatusRunning, true)
	seedVM("vm-local", "nod_host_local", db.StatusRunning, true)

	summary := srv.reconcileClusterOnce(ctx, false)
	if summary.DeletedWorkerVMs != 1 {
		t.Fatalf("expected 1 deleted-worker VM stopped, got %+v", summary)
	}
	if summary.OfflineWorkerVMs != 2 {
		t.Fatalf("expected 2 offline-worker VMs stopped, got %+v", summary)
	}

	// Recent offline worker VM must remain running.
	if v, _ := st.GetVM(ctx, "vm-recent"); v == nil || v.Status != db.StatusRunning || v.PID != 1234 {
		t.Fatalf("expected vm-recent untouched within grace period, got %+v", v)
	}
	// Old offline worker VMs must be stopped with PID=0 and DesiredRunning preserved.
	for _, id := range []string{"vm-old-run", "vm-old-boot"} {
		v, _ := st.GetVM(ctx, id)
		if v == nil || v.Status != db.StatusStopped || v.PID != 0 || !v.DesiredRunning {
			t.Fatalf("expected %s stopped with PID=0 and DesiredRunning=true, got %+v", id, v)
		}
	}
	// Deleted worker VM must be stopped with PID=0 and DesiredRunning cleared (record retained).
	if v, _ := st.GetVM(ctx, "vm-deleted"); v == nil || v.Status != db.StatusStopped || v.PID != 0 || v.DesiredRunning {
		t.Fatalf("expected vm-deleted stopped with DesiredRunning=false, got %+v", v)
	}
	// Local host VM must never be touched by remote worker sweep.
	if v, _ := st.GetVM(ctx, "vm-local"); v == nil || v.Status != db.StatusRunning {
		t.Fatalf("expected vm-local untouched, got %+v", v)
	}
}

func TestDeleteWorkerImmediatelyStopsDanglingVMs(t *testing.T) {
	srv, st := newReconcilerTestServer(t, DefaultReconcilerConfig())
	ctx := context.Background()
	now := time.Now().UTC()

	if err := st.SaveWorkerNode(ctx, &db.WorkerNode{
		ID:        "wrk-del",
		Name:      "wrk-del",
		PoolID:    "default",
		Status:    "offline",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("save worker: %v", err)
	}
	if err := st.SaveVM(ctx, &db.VM{
		ID:             "vm-on-del",
		InternalID:     "int-vm-on-del",
		Name:           "vm-on-del",
		OwnerID:        "default",
		WorkerID:       "wrk-del",
		PoolID:         "default",
		Status:         db.StatusRunning,
		DesiredRunning: true,
		PID:            4242,
		CreatedAt:      now,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatalf("save vm: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/workers/wrk-del", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 deleting worker, got %d: %s", rec.Code, rec.Body.String())
	}

	v, err := st.GetVM(ctx, "vm-on-del")
	if err != nil || v == nil {
		t.Fatalf("expected vm record retained after worker delete, err=%v v=%+v", err, v)
	}
	if v.Status != db.StatusStopped || v.PID != 0 || v.DesiredRunning {
		t.Fatalf("expected dangling vm stopped with PID=0 and DesiredRunning=false, got %+v", v)
	}
}

func TestReconcilerSingleFlightAndBackoff(t *testing.T) {
	cfg := DefaultReconcilerConfig()
	cfg.MinRetryBackoff = 50 * time.Millisecond
	cfg.MaxRetryBackoff = 200 * time.Millisecond
	r := newWorkerReconciler(cfg)

	if !r.tryBegin("wrk-1") {
		t.Fatalf("expected first tryBegin to succeed")
	}
	if r.tryBegin("wrk-1") {
		t.Fatalf("expected concurrent tryBegin to be rejected")
	}

	r.finish("wrk-1", context.DeadlineExceeded, 0)
	if r.isDue("wrk-1", time.Now().UTC()) {
		t.Fatalf("expected worker not immediately due after failure backoff")
	}
	r.mu.Lock()
	fails := r.states["wrk-1"].consecutiveFailures
	r.mu.Unlock()
	if fails != 1 {
		t.Fatalf("expected consecutiveFailures=1, got %d", fails)
	}

	// Success resets backoff and clears error.
	if !r.tryBegin("wrk-1") {
		t.Fatalf("expected tryBegin after finish to succeed")
	}
	r.finish("wrk-1", nil, 3)
	r.mu.Lock()
	st := r.states["wrk-1"]
	fails = st.consecutiveFailures
	orphans := st.lastOrphanCount
	r.mu.Unlock()
	if fails != 0 || orphans != 3 {
		t.Fatalf("expected reset failures and orphan count=3, got fails=%d orphans=%d", fails, orphans)
	}
}

func TestReconcilerConfigClampsMaxBackoffToMinBackoff(t *testing.T) {
	cfg := ReconcilerConfig{
		MinRetryBackoff: 10 * time.Minute,
	}.withDefaults()
	if cfg.MaxRetryBackoff != 10*time.Minute {
		t.Fatalf("expected MaxRetryBackoff clamped to MinRetryBackoff (10m), got %v", cfg.MaxRetryBackoff)
	}
	cfgZero := ReconcilerConfig{}.withDefaults()
	def := DefaultReconcilerConfig()
	if cfgZero.MinRetryBackoff != def.MinRetryBackoff || cfgZero.MaxRetryBackoff != def.MaxRetryBackoff {
		t.Fatalf("expected default backoffs %v..%v, got %v..%v", def.MinRetryBackoff, def.MaxRetryBackoff, cfgZero.MinRetryBackoff, cfgZero.MaxRetryBackoff)
	}
}
