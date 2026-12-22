package worker

import (
	"testing"

	"github.com/Rashid2G/compute/pkg/api"
)

func TestVMCreateRequestFromWorkerPayload_ForwardsCloneFrom(t *testing.T) {
	payload := api.WorkerVMCreateRequest{
		Name:      "clone-child",
		OwnerID:   "usr_test",
		CloneFrom: "vm-src-internal-id",
		DiskGB:    20,
	}

	got := vmCreateRequestFromWorkerPayload(payload)
	if got.CloneFrom != "vm-src-internal-id" {
		t.Fatalf("expected CloneFrom %q, got %q", "vm-src-internal-id", got.CloneFrom)
	}
	if got.DiskGB != 20 {
		t.Fatalf("expected DiskGB 20, got %d", got.DiskGB)
	}
	if got.Name != "clone-child" {
		t.Fatalf("expected Name %q, got %q", "clone-child", got.Name)
	}
}
