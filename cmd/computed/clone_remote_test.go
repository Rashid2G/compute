package main

import (
	"context"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/vm"
)

func TestDispatchRemoteVMCreate_CloneFromValidation(t *testing.T) {
	s, _ := newInvitesTestServer(t)
	ctx := context.Background()

	// Seed a VM residing on worker-a.
	src := &db.VM{
		ID:         "vm-src-a",
		InternalID: "vm-src-a-int",
		Name:       "fc-e2e-1",
		OwnerID:    "default",
		WorkerID:   "wrk-a",
		PoolID:     "default",
		VCPUs:      1,
		MemoryMB:   2048,
		DiskMB:     10240,
		Status:     db.StatusStopped,
	}
	if err := s.saveVMRecord(ctx, src); err != nil {
		t.Fatalf("save source VM: %v", err)
	}

	t.Run("missing clone source returns clear error", func(t *testing.T) {
		_, err := s.dispatchRemoteVMCreate(ctx, vm.CreateRequest{
			Name:      "clone-missing",
			OwnerID:   "default",
			CloneFrom: "does-not-exist",
		}, &db.WorkerNode{ID: "wrk-a", PoolID: "default"})
		if err == nil {
			t.Fatal("expected error for missing clone source, got nil")
		}
		if !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected 'not found' error, got: %v", err)
		}
	})

	t.Run("cross-node clone without migration returns clear error", func(t *testing.T) {
		_, err := s.dispatchRemoteVMCreate(ctx, vm.CreateRequest{
			Name:      "clone-cross-node",
			OwnerID:   "default",
			CloneFrom: src.InternalID,
		}, &db.WorkerNode{ID: "wrk-b", PoolID: "default"})
		if err == nil {
			t.Fatal("expected error for cross-node clone, got nil")
		}
		if !strings.Contains(err.Error(), "cross-node") {
			t.Fatalf("expected cross-node error, got: %v", err)
		}
	})
}
