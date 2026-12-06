package db

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerPoolLookupAndDeleteByName(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "compute-db-pool-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	store, err := NewStore(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	pool := &WorkerPool{ID: "pool_test1", Name: "gpu-pool", LabelsJSON: "{}", PolicyJSON: "{}"}
	if err := store.SaveWorkerPool(ctx, pool); err != nil {
		t.Fatalf("SaveWorkerPool: %v", err)
	}

	byName, err := store.GetWorkerPool(ctx, "gpu-pool")
	if err != nil {
		t.Fatalf("GetWorkerPool by name: %v", err)
	}
	if byName == nil || byName.ID != pool.ID {
		t.Fatalf("GetWorkerPool by name = %+v, want ID %q", byName, pool.ID)
	}

	byID, err := store.GetWorkerPool(ctx, pool.ID)
	if err != nil {
		t.Fatalf("GetWorkerPool by id: %v", err)
	}
	if byID == nil || byID.Name != pool.Name {
		t.Fatalf("GetWorkerPool by id = %+v, want name %q", byID, pool.Name)
	}

	if err := store.DeleteWorkerPool(ctx, "gpu-pool"); err != nil {
		t.Fatalf("DeleteWorkerPool by name: %v", err)
	}
	deleted, err := store.GetWorkerPool(ctx, pool.ID)
	if err != nil {
		t.Fatalf("GetWorkerPool after delete: %v", err)
	}
	if deleted != nil {
		t.Fatalf("pool still present after delete: %+v", deleted)
	}
}

func TestEnsureDefaultWorkerPool_ConsolidatesLegacyPoolDefault(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := NewStore(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	now := time.Now().UTC()

	// Seed a legacy "pool_default" row, a duplicate "default" row, and references
	// across nodes, worker_nodes, vms, worker_tokens, and jobs.
	if err := store.SaveWorkerPool(ctx, &WorkerPool{
		ID:         "pool_default",
		Name:       "default",
		LabelsJSON: `{"legacy":"true"}`,
		PolicyJSON: `{}`,
	}); err != nil {
		t.Fatalf("SaveWorkerPool(pool_default): %v", err)
	}
	if err := store.SaveWorkerPool(ctx, &WorkerPool{
		ID:         "default",
		Name:       "default",
		LabelsJSON: `{"tier":"kvm-baremetal","region":"local"}`,
		PolicyJSON: `{}`,
	}); err != nil {
		t.Fatalf("SaveWorkerPool(default): %v", err)
	}

	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO users (id, email, username, password_hash, role, created_at, updated_at)
		VALUES ('usr_pool_test', 'pool@compute.local', 'pooluser', 'hash', 'user', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO nodes (id, name, role, status, underlay_ip, arch, total_vcpus, total_mem_mb, total_disk_mb, agent_version, fc_version, created_at, updated_at, organization_id, pool_id)
		VALUES ('nod_pool_test', 'node-pool-test', 'remote', 'ready', '10.0.0.5', 'amd64', 4, 8192, 50000, '1.0', '1.17', ?, ?, 'org_default', 'pool_default')
	`, now, now); err != nil {
		t.Fatalf("insert node: %v", err)
	}
	if err := store.SaveWorkerNode(ctx, &WorkerNode{
		ID:     "nod_worker_legacy",
		Name:   "worker-legacy",
		PoolID: "pool_default",
		Status: "ready",
	}); err != nil {
		t.Fatalf("SaveWorkerNode: %v", err)
	}
	if err := store.SaveVM(ctx, &VM{
		ID:                     "vm-legacy-pool",
		InternalID:             "ins_legacy_pool",
		OwnerID:                "default",
		Name:                   "vm-legacy-pool",
		Status:                 StatusStopped,
		VCPUs:                  1,
		MemoryMB:               512,
		DiskMB:                 512,
		IPAddress:              "172.16.0.42",
		MACAddress:             "06:00:ac:10:00:2a",
		TAPDevice:              "tap42",
		PoolID:                 "pool_default",
		PendingMigrationPoolID: "pool_default",
	}); err != nil {
		t.Fatalf("SaveVM: %v", err)
	}
	if err := store.SaveWorkerToken(ctx, &WorkerToken{
		Token:      "tok_legacy_pool",
		Name:       "legacy-tok",
		PoolID:     "pool_default",
		LabelsJSON: "{}",
		ExpiresAt:  now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveWorkerToken: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO jobs (id, organization_id, owner_id, pool_id, type, state, spec_json, queued_at, created_at, updated_at)
		VALUES ('job_legacy_pool', 'org_default', 'usr_pool_test', 'pool_default', 'exec', 'queued', '{}', ?, ?, ?)
	`, now, now, now); err != nil {
		t.Fatalf("insert job: %v", err)
	}

	// Run twice to verify idempotency.
	if err := store.EnsureDefaultWorkerPool(ctx); err != nil {
		t.Fatalf("first EnsureDefaultWorkerPool failed: %v", err)
	}
	if err := store.EnsureDefaultWorkerPool(ctx); err != nil {
		t.Fatalf("second EnsureDefaultWorkerPool failed: %v", err)
	}

	pools, err := store.ListWorkerPools(ctx)
	if err != nil {
		t.Fatalf("ListWorkerPools: %v", err)
	}
	if len(pools) != 1 || pools[0].ID != "default" || pools[0].Name != "default" {
		t.Fatalf("expected single canonical default pool, got %+v", pools)
	}

	fkRows, err := store.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("PRAGMA foreign_key_check: %v", err)
	}
	defer fkRows.Close()
	if fkRows.Next() {
		t.Fatalf("unexpected foreign key violation after EnsureDefaultWorkerPool")
	}

	var nodePool string
	if err := store.db.QueryRowContext(ctx, `SELECT pool_id FROM nodes WHERE id = 'nod_pool_test'`).Scan(&nodePool); err != nil || nodePool != "default" {
		t.Fatalf("nodes.pool_id = %q (err=%v), want default", nodePool, err)
	}
	wn, err := store.GetWorkerNode(ctx, "nod_worker_legacy")
	if err != nil || wn == nil || wn.PoolID != "default" {
		t.Fatalf("worker_nodes.pool_id = %+v (err=%v), want default", wn, err)
	}
	vmRec, err := store.GetVM(ctx, "vm-legacy-pool")
	if err != nil || vmRec == nil || vmRec.PoolID != "default" || vmRec.PendingMigrationPoolID != "default" {
		t.Fatalf("vm pool fields = %+v (err=%v), want default", vmRec, err)
	}
	tok, err := store.GetWorkerToken(ctx, "tok_legacy_pool")
	if err != nil || tok == nil || tok.PoolID != "default" {
		t.Fatalf("worker_tokens.pool_id = %+v (err=%v), want default", tok, err)
	}
	var jobPool string
	if err := store.db.QueryRowContext(ctx, `SELECT pool_id FROM jobs WHERE id = 'job_legacy_pool'`).Scan(&jobPool); err != nil || jobPool != "default" {
		t.Fatalf("jobs.pool_id = %q (err=%v), want default", jobPool, err)
	}
}
