package vm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/config"
)

func TestCreateVM_CloneFromCopiesSourceRootfsDisk(t *testing.T) {
	m, _, _, _ := testManager(t)
	ctx := context.Background()

	src, err := m.CreateVM(ctx, CreateRequest{
		Name:    "fc-e2e-1",
		OwnerID: "usr_alice",
	})
	if err != nil {
		t.Fatalf("CreateVM source: %v", err)
	}

	const marker = "CLONE-MARKER-CONTENT-12345"
	if err := os.WriteFile(src.DiskPath, []byte(marker), 0644); err != nil {
		t.Fatalf("write marker to source disk: %v", err)
	}

	cloned, err := m.CreateVM(ctx, CreateRequest{
		Name:      "fc-e2e-clone",
		OwnerID:   "usr_alice",
		CloneFrom: src.ID,
	})
	if err != nil {
		t.Fatalf("CreateVM clone: %v", err)
	}

	got := readDiskPrefix(cloned.DiskPath, len(marker))
	if got != marker {
		t.Fatalf("cloned rootfs missing source marker: got %q, want %q", got, marker)
	}
	if filepath.Clean(cloned.DiskPath) == filepath.Clean(src.DiskPath) {
		t.Fatalf("cloned disk path must be distinct from source disk path")
	}
}

func TestCreateVM_CloneFromMissingSourceFails(t *testing.T) {
	m, _, _, _ := testManager(t)
	ctx := context.Background()

	_, err := m.CreateVM(ctx, CreateRequest{
		Name:      "orphan-clone",
		OwnerID:   "usr_alice",
		CloneFrom: "does-not-exist",
	})
	if err == nil {
		t.Fatal("expected error when cloning from missing source VM, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func TestCreateVM_DefaultDiskSizeAndExplicitOverride(t *testing.T) {
	m, _, _, _ := testManager(t)
	ctx := context.Background()

	defVM, err := m.CreateVM(ctx, CreateRequest{
		Name:    "default-disk-vm",
		OwnerID: "usr_alice",
	})
	if err != nil {
		t.Fatalf("CreateVM default disk: %v", err)
	}
	if defVM.DiskMB != config.DefaultDiskSizeMB {
		t.Fatalf("expected default DiskMB %d (10 GB), got %d", config.DefaultDiskSizeMB, defVM.DiskMB)
	}

	// Ensure default fits easily on a 30-40 GB cloud worker disk (e.g. 40960 MB).
	if defVM.DiskMB > 30*1024 {
		t.Fatalf("default disk %d MB is too large for small 30-40 GB cloud worker disks", defVM.DiskMB)
	}

	explicitGB, err := m.CreateVM(ctx, CreateRequest{
		Name:    "explicit-50gb-vm",
		OwnerID: "usr_alice",
		DiskGB:  50,
	})
	if err != nil {
		t.Fatalf("CreateVM explicit 50GB: %v", err)
	}
	if explicitGB.DiskMB != config.DiskSize50GB {
		t.Fatalf("expected explicit 50GB (%d MB), got %d MB", config.DiskSize50GB, explicitGB.DiskMB)
	}

	explicitMB, err := m.CreateVM(ctx, CreateRequest{
		Name:    "explicit-2048mb-vm",
		OwnerID: "usr_alice",
		DiskMB:  2048,
	})
	if err != nil {
		t.Fatalf("CreateVM explicit 2048MB: %v", err)
	}
	if explicitMB.DiskMB != 2048 {
		t.Fatalf("expected explicit 2048 MB, got %d MB", explicitMB.DiskMB)
	}
}

func TestCreateVM_TwoDefaultVMsFitOn36GBWorker(t *testing.T) {
	m, _, _, _ := testManager(t)
	m.SetResourceLimits(config.ResourceLimits{
		MaxTotalVCPUs:    8,
		MaxTotalMemoryMB: 16384,
		MaxTotalDiskMB:   36560, // ~36 GB allocated worker disk from live GCP testing
	})
	ctx := context.Background()

	vm1, err := m.CreateVM(ctx, CreateRequest{
		Name:     "fc-e2e-1",
		OwnerID:  "usr_alice",
		VCPUs:    1,
		MemoryMB: 512,
	})
	if err != nil {
		t.Fatalf("first default VM create failed: %v", err)
	}
	if vm1.DiskMB != config.DiskSize10GB {
		t.Fatalf("expected first VM DiskMB %d (10 GB), got %d", config.DiskSize10GB, vm1.DiskMB)
	}

	vm2, err := m.CreateVM(ctx, CreateRequest{
		Name:     "fc-e2e-2",
		OwnerID:  "usr_alice",
		VCPUs:    1,
		MemoryMB: 512,
	})
	if err != nil {
		t.Fatalf("second default VM create failed on 36560 MB worker: %v", err)
	}
	if vm2.DiskMB != config.DiskSize10GB {
		t.Fatalf("expected second VM DiskMB %d (10 GB), got %d", config.DiskSize10GB, vm2.DiskMB)
	}
}
