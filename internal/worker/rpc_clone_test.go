package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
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

func TestDispatchRPC_VMClonePreservesRootfsMarker(t *testing.T) {
	tmp := t.TempDir()
	store, err := db.NewStore(filepath.Join(tmp, "worker.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	imagesDir := filepath.Join(tmp, "images")
	vmsDir := filepath.Join(tmp, "vms")
	_ = os.MkdirAll(imagesDir, 0o755)
	_ = os.MkdirAll(vmsDir, 0o755)
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        vmsDir,
	})
	if err != nil {
		t.Fatalf("storage manager: %v", err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "10.50.0.0/16"}, noopNetRunner{})
	if err != nil {
		t.Fatalf("network manager: %v", err)
	}
	vmMgr := vm.NewManager(vm.Config{
		ManagedByControlPlane: true,
		Defaults: config.DefaultsConfig{
			VCPUs:      1,
			MemoryMB:   512,
			DiskSizeMB: 4096,
			Image:      "ubuntu-24",
		},
	}, store, netMgr, storMgr)
	client := &Client{
		Config: Config{
			StateDir:  tmp,
			ImagesDir: imagesDir,
			VMsDir:    vmsDir,
		},
		Supervisor: NewMicroVMSupervisor(vmMgr, 5*time.Second),
		VMManager:  vmMgr,
	}
	ctx := context.Background()

	// Seed a minimal base kernel and rootfs image so vm.create succeeds.
	if err := os.WriteFile(filepath.Join(client.Config.ImagesDir, "vmlinux"), []byte("kernel"), 0o644); err != nil {
		t.Fatalf("write kernel: %v", err)
	}
	if err := os.WriteFile(filepath.Join(client.Config.ImagesDir, "ubuntu-24.04.ext4"), []byte("base-rootfs"), 0o644); err != nil {
		t.Fatalf("write base rootfs: %v", err)
	}

	// Create source VM via vm.create RPC.
	createPayload, err := json.Marshal(api.WorkerVMCreateRequest{
		Name:     "fc-e2e-1",
		OwnerID:  "usr_alice",
		VCPUs:    1,
		MemoryMB: 512,
		DiskMB:   1024,
	})
	if err != nil {
		t.Fatalf("marshal vm.create payload: %v", err)
	}
	rawSrc, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		Method:  "vm.create",
		Payload: createPayload,
	})
	if err != nil {
		t.Fatalf("dispatchRPC vm.create failed: %v", err)
	}
	srcVM, ok := rawSrc.(*db.VM)
	if !ok || srcVM == nil {
		t.Fatalf("expected *db.VM from vm.create, got %T", rawSrc)
	}

	// Write a marker directly into the source VM's rootfs.ext4.
	const marker = "CLONE_MARKER_C3"
	if err := os.WriteFile(srcVM.DiskPath, []byte(marker), 0o644); err != nil {
		t.Fatalf("write marker to source rootfs: %v", err)
	}

	// Clone via vm.clone RPC using the source's internal ID (matching dispatchRemoteVMCreate).
	clonePayload, err := json.Marshal(api.WorkerVMCloneRequest{
		SourceVMID: srcVM.InternalID,
		Create: api.WorkerVMCreateRequest{
			Name:      "fc-e2e-clone",
			OwnerID:   "usr_alice",
			CloneFrom: srcVM.InternalID,
			VCPUs:     1,
			MemoryMB:  512,
			DiskMB:    1024,
		},
	})
	if err != nil {
		t.Fatalf("marshal vm.clone payload: %v", err)
	}
	rawClone, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		Method:  "vm.clone",
		Payload: clonePayload,
	})
	if err != nil {
		t.Fatalf("dispatchRPC vm.clone failed: %v", err)
	}
	clonedVM, ok := rawClone.(*db.VM)
	if !ok || clonedVM == nil {
		t.Fatalf("expected *db.VM from vm.clone, got %T", rawClone)
	}

	if filepath.Clean(clonedVM.DiskPath) == filepath.Clean(srcVM.DiskPath) {
		t.Fatalf("cloned disk path must be distinct from source disk path: %q", clonedVM.DiskPath)
	}
	f, err := os.Open(clonedVM.DiskPath)
	if err != nil {
		t.Fatalf("open cloned rootfs: %v", err)
	}
	defer f.Close()
	buf := make([]byte, len(marker))
	if _, err := f.Read(buf); err != nil {
		t.Fatalf("read cloned rootfs prefix: %v", err)
	}
	if !bytes.Equal(buf, []byte(marker)) {
		t.Fatalf("cloned rootfs missing marker: got %q, want %q", string(buf), marker)
	}
}
