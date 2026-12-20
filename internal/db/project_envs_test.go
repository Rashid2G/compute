package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func openProjectEnvsTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "project_envs_test.db")
	s, err := NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestProjectEnvironment_CRUDAndUniqueByOwnerHashArch(t *testing.T) {
	s := openProjectEnvsTestStore(t)
	ctx := context.Background()

	// Insert amd64 artifact for user-a
	amd64Env := &ProjectEnvironment{
		OwnerID:     "user-a",
		ProjectName: "web-app",
		EnvHash:     "sha256:abc123",
		Arch:        "amd64",
		ArtifactRef: "oci://local/env:amd64-v1",
		SpecJSON:    `{"node":"20"}`,
		SizeBytes:   100 * 1024 * 1024,
		Status:      "building",
	}
	if err := s.SaveProjectEnvironment(ctx, amd64Env); err != nil {
		t.Fatalf("SaveProjectEnvironment(amd64): %v", err)
	}
	if amd64Env.ID == "" {
		t.Fatal("expected generated ID for amd64Env")
	}
	if amd64Env.Runtime != "firecracker" {
		t.Fatalf("expected default runtime firecracker, got %q", amd64Env.Runtime)
	}
	origID := amd64Env.ID
	origCreatedAt := amd64Env.CreatedAt

	// Same (owner_id, env_hash), different arch must be allowed as a distinct row
	arm64Env := &ProjectEnvironment{
		OwnerID:     "user-a",
		ProjectName: "web-app",
		EnvHash:     "sha256:abc123",
		Arch:        "arm64",
		ArtifactRef: "oci://local/env:arm64-v1",
		SizeBytes:   90 * 1024 * 1024,
		Status:      "ready",
	}
	if err := s.SaveProjectEnvironment(ctx, arm64Env); err != nil {
		t.Fatalf("SaveProjectEnvironment(arm64): %v", err)
	}
	if arm64Env.ID == origID {
		t.Fatalf("expected distinct row ID for arm64, got same ID %q", arm64Env.ID)
	}

	// Same (env_hash, arch), different owner must also be allowed
	otherOwnerEnv := &ProjectEnvironment{
		OwnerID:     "user-b",
		ProjectName: "web-app",
		EnvHash:     "sha256:abc123",
		Arch:        "amd64",
		ArtifactRef: "oci://local/env:userb-amd64",
		SizeBytes:   110 * 1024 * 1024,
		Status:      "ready",
	}
	if err := s.SaveProjectEnvironment(ctx, otherOwnerEnv); err != nil {
		t.Fatalf("SaveProjectEnvironment(user-b amd64): %v", err)
	}

	// Upsert on (owner_id, env_hash, arch) with a different/empty ID must update existing row and preserve id & created_at
	upsert := &ProjectEnvironment{
		OwnerID:     "user-a",
		ProjectName: "web-app-renamed",
		EnvHash:     "sha256:abc123",
		Arch:        "amd64",
		Runtime:     "docker",
		ArtifactRef: "oci://local/env:amd64-v2",
		SpecJSON:    `{"node":"22"}`,
		SizeBytes:   120 * 1024 * 1024,
		Status:      "ready",
	}
	if err := s.SaveProjectEnvironment(ctx, upsert); err != nil {
		t.Fatalf("SaveProjectEnvironment(upsert): %v", err)
	}
	if upsert.ID != origID {
		t.Fatalf("expected upsert to preserve ID %q, got %q", origID, upsert.ID)
	}
	if !upsert.CreatedAt.Equal(origCreatedAt) {
		t.Fatalf("expected upsert to preserve CreatedAt %v, got %v", origCreatedAt, upsert.CreatedAt)
	}

	// Verify GetProjectEnvironment respects ownerID
	gotOther, err := s.GetProjectEnvironment(ctx, "user-b", origID)
	if err != nil {
		t.Fatalf("GetProjectEnvironment(wrong owner): %v", err)
	}
	if gotOther != nil {
		t.Fatalf("expected nil when querying wrong owner, got %+v", gotOther)
	}

	got, err := s.GetProjectEnvironment(ctx, "user-a", origID)
	if err != nil {
		t.Fatalf("GetProjectEnvironment: %v", err)
	}
	if got == nil || got.ProjectName != "web-app-renamed" || got.Runtime != "docker" || got.Status != "ready" || got.ArtifactRef != "oci://local/env:amd64-v2" || got.SizeBytes != 120*1024*1024 {
		t.Fatalf("unexpected fetched env after upsert: %+v", got)
	}

	// Verify GetProjectEnvironmentByHash
	byHash, err := s.GetProjectEnvironmentByHash(ctx, "user-a", "sha256:abc123", "arm64")
	if err != nil {
		t.Fatalf("GetProjectEnvironmentByHash: %v", err)
	}
	if byHash == nil || byHash.ID != arm64Env.ID {
		t.Fatalf("expected arm64 env %q, got %+v", arm64Env.ID, byHash)
	}

	// Verify update by explicit ID
	got.ArtifactRef = "oci://local/env:amd64-v3"
	if err := s.SaveProjectEnvironment(ctx, got); err != nil {
		t.Fatalf("SaveProjectEnvironment(update by ID): %v", err)
	}
	gotAgain, err := s.GetProjectEnvironment(ctx, "", origID)
	if err != nil || gotAgain == nil || gotAgain.ArtifactRef != "oci://local/env:amd64-v3" {
		t.Fatalf("expected updated artifact ref v3, got %+v (err=%v)", gotAgain, err)
	}

	// Verify ListProjectEnvironments scoping
	listA, err := s.ListProjectEnvironments(ctx, "user-a")
	if err != nil {
		t.Fatalf("ListProjectEnvironments(user-a): %v", err)
	}
	if len(listA) != 2 {
		t.Fatalf("expected 2 envs for user-a, got %d", len(listA))
	}
	listAll, err := s.ListProjectEnvironments(ctx, "")
	if err != nil {
		t.Fatalf("ListProjectEnvironments(all): %v", err)
	}
	if len(listAll) != 3 {
		t.Fatalf("expected 3 envs total, got %d", len(listAll))
	}

	// Invalid status must violate CHECK constraint
	bad := &ProjectEnvironment{
		OwnerID:     "user-a",
		ProjectName: "bad-env",
		EnvHash:     "sha256:bad",
		Status:      "bogus",
	}
	if err := s.SaveProjectEnvironment(ctx, bad); err == nil {
		t.Fatal("expected CHECK constraint error for invalid status")
	}

	// Delete scoped to wrong owner should not remove row
	if err := s.DeleteProjectEnvironment(ctx, "user-b", origID); err != nil {
		t.Fatalf("DeleteProjectEnvironment(wrong owner): %v", err)
	}
	stillThere, err := s.GetProjectEnvironment(ctx, "user-a", origID)
	if err != nil || stillThere == nil {
		t.Fatalf("env should not have been deleted by wrong owner, got %+v (err=%v)", stillThere, err)
	}

	// Delete by owning user
	if err := s.DeleteProjectEnvironment(ctx, "user-a", origID); err != nil {
		t.Fatalf("DeleteProjectEnvironment: %v", err)
	}
	deleted, err := s.GetProjectEnvironment(ctx, "user-a", origID)
	if err != nil || deleted != nil {
		t.Fatalf("expected deleted env to be nil, got %+v (err=%v)", deleted, err)
	}
}

func TestProjectEnvironment_Touch(t *testing.T) {
	s := openProjectEnvsTestStore(t)
	ctx := context.Background()

	oldTime := time.Now().UTC().Add(-48 * time.Hour)
	env := &ProjectEnvironment{
		OwnerID:     "user-a",
		ProjectName: "touch-app",
		EnvHash:     "sha256:touch",
		SizeBytes:   100,
		Status:      "ready",
		LastUsedAt:  oldTime,
		CreatedAt:   oldTime,
	}
	if err := s.SaveProjectEnvironment(ctx, env); err != nil {
		t.Fatalf("SaveProjectEnvironment: %v", err)
	}

	before := time.Now().UTC().Add(-time.Second)
	if err := s.TouchProjectEnvironment(ctx, env.ID); err != nil {
		t.Fatalf("TouchProjectEnvironment: %v", err)
	}

	got, err := s.GetProjectEnvironment(ctx, "user-a", env.ID)
	if err != nil || got == nil {
		t.Fatalf("GetProjectEnvironment: %v (env=%v)", err, got)
	}
	if !got.LastUsedAt.After(before) {
		t.Fatalf("expected LastUsedAt after %v, got %v", before, got.LastUsedAt)
	}
}

func TestProjectEnvironment_PruneTTLExpiryAndLRU(t *testing.T) {
	s := openProjectEnvsTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	envs := []*ProjectEnvironment{
		{
			ID:          "penv_expired",
			OwnerID:     "user-a",
			ProjectName: "old",
			EnvHash:     "h-expired",
			SizeBytes:   500,
			Status:      "ready",
			LastUsedAt:  now.Add(-48 * time.Hour),
		},
		{
			ID:          "penv_lru1",
			OwnerID:     "user-a",
			ProjectName: "lru1",
			EnvHash:     "h-lru1",
			SizeBytes:   400,
			Status:      "ready",
			LastUsedAt:  now.Add(-6 * time.Hour),
		},
		{
			ID:          "penv_lru2",
			OwnerID:     "user-a",
			ProjectName: "lru2",
			EnvHash:     "h-lru2",
			SizeBytes:   400,
			Status:      "ready",
			LastUsedAt:  now.Add(-4 * time.Hour),
		},
		{
			ID:          "penv_mru1",
			OwnerID:     "user-a",
			ProjectName: "mru1",
			EnvHash:     "h-mru1",
			SizeBytes:   300,
			Status:      "ready",
			LastUsedAt:  now.Add(-2 * time.Hour),
		},
		{
			ID:          "penv_mru2",
			OwnerID:     "user-a",
			ProjectName: "mru2",
			EnvHash:     "h-mru2",
			SizeBytes:   300,
			Status:      "ready",
			LastUsedAt:  now.Add(-1 * time.Hour),
		},
	}
	for _, env := range envs {
		if err := s.SaveProjectEnvironment(ctx, env); err != nil {
			t.Fatalf("SaveProjectEnvironment(%s): %v", env.ID, err)
		}
	}

	// TTL=24h should evict penv_expired (500 bytes), leaving 400+400+300+300=1400 bytes.
	// maxBytes=650 should then evict penv_lru1 (400) -> 1000 bytes, then penv_lru2 (400) -> 600 bytes (<= 650).
	evicted, err := s.PruneProjectEnvironmentsLRU(ctx, 650, 24*time.Hour)
	if err != nil {
		t.Fatalf("PruneProjectEnvironmentsLRU: %v", err)
	}
	if len(evicted) != 3 {
		t.Fatalf("expected 3 evicted envs, got %d: %+v", len(evicted), evicted)
	}
	wantOrder := []string{"penv_expired", "penv_lru1", "penv_lru2"}
	for i, wantID := range wantOrder {
		if evicted[i].ID != wantID {
			t.Fatalf("evicted[%d] = %q, want %q", i, evicted[i].ID, wantID)
		}
		if evicted[i].Status != "pruned" {
			t.Fatalf("evicted[%d].Status = %q, want pruned", i, evicted[i].Status)
		}
	}

	remaining, err := s.ListProjectEnvironments(ctx, "")
	if err != nil {
		t.Fatalf("ListProjectEnvironments: %v", err)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected 2 remaining envs, got %d", len(remaining))
	}
	if remaining[0].ID != "penv_mru2" || remaining[1].ID != "penv_mru1" {
		t.Fatalf("unexpected remaining order: [%s, %s]", remaining[0].ID, remaining[1].ID)
	}

	// Re-running prune with same limits is a no-op
	evictedAgain, err := s.PruneProjectEnvironmentsLRU(ctx, 650, 24*time.Hour)
	if err != nil {
		t.Fatalf("second PruneProjectEnvironmentsLRU: %v", err)
	}
	if len(evictedAgain) != 0 {
		t.Fatalf("expected 0 evicted on second prune, got %d", len(evictedAgain))
	}
}

func TestVM_ProjectKeyEnvHashAndFindWarmProjectVM(t *testing.T) {
	s := openProjectEnvsTestStore(t)
	ctx := context.Background()

	// Empty projectKey/envHash never matches
	if vm, err := s.FindWarmProjectVM(ctx, "user-a", "", ""); err != nil || vm != nil {
		t.Fatalf("expected nil for empty projectKey/envHash, got %+v (err=%v)", vm, err)
	}

	// Helper to save a VM and explicitly set updated_at for deterministic ordering
	saveVM := func(id, owner, projectKey, envHash string, status VMStatus, updatedAt time.Time) {
		t.Helper()
		vm := &VM{
			ID:         id,
			Name:       id,
			OwnerID:    owner,
			Status:     status,
			VCPUs:      2,
			MemoryMB:   1024,
			DiskMB:     4096,
			ProjectKey: projectKey,
			EnvHash:    envHash,
		}
		if err := s.SaveVM(ctx, vm); err != nil {
			t.Fatalf("SaveVM(%s): %v", id, err)
		}
		if _, err := s.writer().ExecContext(ctx, `UPDATE vms SET updated_at = ? WHERE id = ?`, updatedAt.UTC(), id); err != nil {
			t.Fatalf("update updated_at(%s): %v", id, err)
		}
	}

	base := time.Now().UTC()
	saveVM("vm-failed", "user-a", "proj-1", "hash-1", StatusFailed, base.Add(10*time.Minute))
	saveVM("vm-stopped-new", "user-a", "proj-1", "hash-1", StatusStopped, base.Add(5*time.Minute))
	saveVM("vm-running-old", "user-a", "proj-1", "hash-1", StatusRunning, base.Add(-10*time.Minute))
	saveVM("vm-running-new", "user-a", "proj-1", "hash-1", StatusRunning, base.Add(-1*time.Minute))
	saveVM("vm-other-hash", "user-a", "proj-1", "hash-2", StatusRunning, base.Add(20*time.Minute))
	saveVM("vm-other-owner", "user-b", "proj-1", "hash-1", StatusRunning, base.Add(30*time.Minute))

	// Verify ProjectKey & EnvHash persisted via GetVMByOwner and ListVMsByOwner
	got, err := s.GetVMByOwner(ctx, "user-a", "vm-running-new")
	if err != nil || got == nil {
		t.Fatalf("GetVMByOwner: err=%v vm=%v", err, got)
	}
	if got.ProjectKey != "proj-1" || got.EnvHash != "hash-1" {
		t.Fatalf("expected project_key=proj-1 env_hash=hash-1, got project_key=%q env_hash=%q", got.ProjectKey, got.EnvHash)
	}
	list, err := s.ListVMsByOwner(ctx, "user-a")
	if err != nil {
		t.Fatalf("ListVMsByOwner: %v", err)
	}
	foundInList := false
	for _, vm := range list {
		if vm.ID == "vm-running-new" {
			foundInList = true
			if vm.ProjectKey != "proj-1" || vm.EnvHash != "hash-1" {
				t.Fatalf("ListVMsByOwner missing project_key/env_hash: %+v", vm)
			}
		}
	}
	if !foundInList {
		t.Fatal("vm-running-new missing from ListVMsByOwner")
	}

	// FindWarmProjectVM prefers running over stopped/failed, and most recently updated among running
	warm, err := s.FindWarmProjectVM(ctx, "user-a", "proj-1", "hash-1")
	if err != nil {
		t.Fatalf("FindWarmProjectVM: %v", err)
	}
	if warm == nil || warm.ID != "vm-running-new" {
		t.Fatalf("expected vm-running-new, got %+v", warm)
	}

	// After deleting running VMs, falls back to stopped (never failed)
	if err := s.DeleteVMByOwner(ctx, "user-a", "vm-running-new"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVMByOwner(ctx, "user-a", "vm-running-old"); err != nil {
		t.Fatal(err)
	}
	warm2, err := s.FindWarmProjectVM(ctx, "user-a", "proj-1", "hash-1")
	if err != nil {
		t.Fatalf("FindWarmProjectVM after delete: %v", err)
	}
	if warm2 == nil || warm2.ID != "vm-stopped-new" {
		t.Fatalf("expected vm-stopped-new, got %+v", warm2)
	}

	// After deleting stopped VM, only failed remains -> returns nil, nil
	if err := s.DeleteVMByOwner(ctx, "user-a", "vm-stopped-new"); err != nil {
		t.Fatal(err)
	}
	warm3, err := s.FindWarmProjectVM(ctx, "user-a", "proj-1", "hash-1")
	if err != nil || warm3 != nil {
		t.Fatalf("expected nil when only failed VM remains, got %+v (err=%v)", warm3, err)
	}
}
