package vm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/pkg/api"
)

func fileSHA256(t *testing.T, path string) ([sha256.Size]byte, int64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256.Sum256(data), int64(len(data))
}

func TestExportImportFileChunk_SparseZeroSkipping(t *testing.T) {
	const chunkSize = 4 * 1024 * 1024
	const totalSize = 12 * 1024 * 1024

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.ext4")
	dstPath := filepath.Join(dir, "dst.ext4")

	srcFile, err := os.OpenFile(srcPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("create src: %v", err)
	}
	if err := srcFile.Truncate(totalSize); err != nil {
		_ = srcFile.Close()
		t.Fatalf("truncate src: %v", err)
	}
	if _, err := srcFile.WriteAt([]byte("PREFIX-NONZERO"), 0); err != nil {
		_ = srcFile.Close()
		t.Fatalf("write prefix: %v", err)
	}
	if _, err := srcFile.WriteAt([]byte("TAIL-NONZERO"), 8*1024*1024+17); err != nil {
		_ = srcFile.Close()
		t.Fatalf("write tail: %v", err)
	}
	if err := srcFile.Close(); err != nil {
		t.Fatalf("close src: %v", err)
	}

	// Pre-populate dstPath with stale non-zero bytes across all offsets (including the 4 MiB hole)
	// to verify offset 0 O_TRUNC prevents stale bytes from surviving skipped middle zero chunks.
	stale := bytes.Repeat([]byte("S"), totalSize)
	if err := os.WriteFile(dstPath, stale, 0644); err != nil {
		t.Fatalf("write stale dst: %v", err)
	}

	var offset int64
	sawZeroMiddleChunk := false
	for {
		chunk, err := ExportFileChunk(srcPath, offset, chunkSize)
		if err != nil {
			t.Fatalf("ExportFileChunk(offset=%d): %v", offset, err)
		}
		if chunk.Offset == 4*1024*1024 {
			sawZeroMiddleChunk = true
			if chunk.Data != "" || chunk.Gzipped || chunk.RawLength != chunkSize || chunk.EOF {
				t.Fatalf("unexpected zero middle chunk metadata: dataLen=%d gzipped=%v rawLen=%d eof=%v", len(chunk.Data), chunk.Gzipped, chunk.RawLength, chunk.EOF)
			}
		}
		if !(chunk.Data == "" && chunk.Offset > 0) {
			if err := ImportFileChunk(dstPath, chunk.Offset, chunk.TotalSize, chunk.Data, chunk.Gzipped); err != nil {
				t.Fatalf("ImportFileChunk(offset=%d): %v", chunk.Offset, err)
			}
		}
		if chunk.EOF {
			break
		}
		offset += int64(chunk.RawLength)
		if chunk.RawLength <= 0 {
			break
		}
	}

	if !sawZeroMiddleChunk {
		t.Fatalf("expected to observe empty 4 MiB middle chunk")
	}

	wantSum, wantSize := fileSHA256(t, srcPath)
	gotSum, gotSize := fileSHA256(t, dstPath)
	if gotSize != wantSize {
		t.Fatalf("size mismatch: got %d, want %d", gotSize, wantSize)
	}
	if gotSum != wantSum {
		t.Fatalf("checksum mismatch after sparse export/import")
	}
}

func TestExportImportFileChunk_AllZeroFile(t *testing.T) {
	const chunkSize = 4 * 1024 * 1024
	const totalSize = 8 * 1024 * 1024

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "zero-src.ext4")
	dstPath := filepath.Join(dir, "zero-dst.ext4")

	f, err := os.OpenFile(srcPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("create zero src: %v", err)
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		t.Fatalf("truncate zero src: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zero src: %v", err)
	}

	var offset int64
	chunkCount := 0
	for {
		chunk, err := ExportFileChunk(srcPath, offset, chunkSize)
		if err != nil {
			t.Fatalf("ExportFileChunk(offset=%d): %v", offset, err)
		}
		chunkCount++
		if chunk.Data != "" || chunk.Gzipped {
			t.Fatalf("expected all-zero chunk to skip gzip/base64, got dataLen=%d gzipped=%v", len(chunk.Data), chunk.Gzipped)
		}
		if err := ImportFileChunk(dstPath, chunk.Offset, chunk.TotalSize, chunk.Data, chunk.Gzipped); err != nil {
			t.Fatalf("ImportFileChunk(offset=%d): %v", chunk.Offset, err)
		}
		if chunk.EOF {
			break
		}
		offset += int64(chunk.RawLength)
		if chunk.RawLength <= 0 {
			break
		}
	}

	if chunkCount != 2 {
		t.Fatalf("expected 2 chunks for 8 MiB file, got %d", chunkCount)
	}

	wantSum, wantSize := fileSHA256(t, srcPath)
	gotSum, gotSize := fileSHA256(t, dstPath)
	if gotSize != wantSize {
		t.Fatalf("size mismatch: got %d, want %d", gotSize, wantSize)
	}
	if gotSum != wantSum {
		t.Fatalf("checksum mismatch for all-zero sparse file")
	}
}

func TestScanFileDataChunks_SparseAndHashes(t *testing.T) {
	const chunkSize = 4 * 1024 * 1024
	const totalSize = 12 * 1024 * 1024

	dir := t.TempDir()
	path := filepath.Join(dir, "sparse-scan.ext4")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	if err := f.Truncate(totalSize); err != nil {
		_ = f.Close()
		t.Fatalf("truncate: %v", err)
	}
	if _, err := f.WriteAt([]byte("HEAD-NONZERO"), 0); err != nil {
		_ = f.Close()
		t.Fatalf("write head: %v", err)
	}
	// Leave [4 MiB .. 8 MiB) untouched as a sparse zero hole.
	if _, err := f.WriteAt([]byte("TAIL-NONZERO"), 8*1024*1024+5); err != nil {
		_ = f.Close()
		t.Fatalf("write tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	m, err := ScanFileDataChunks(path, chunkSize, true)
	if err != nil {
		t.Fatalf("ScanFileDataChunks: %v", err)
	}
	if m.TotalSize != totalSize || m.ChunkSize != chunkSize {
		t.Fatalf("unexpected artifact metadata: total_size=%d chunk_size=%d", m.TotalSize, m.ChunkSize)
	}
	if len(m.Chunks) != 2 {
		t.Fatalf("expected 2 non-zero chunks (skipping 4 MiB hole), got %d (%+v)", len(m.Chunks), m.Chunks)
	}
	if m.Chunks[0].Offset != 0 || m.Chunks[1].Offset != 8*1024*1024 {
		t.Fatalf("unexpected chunk offsets: %+v", m.Chunks)
	}
	for i, ch := range m.Chunks {
		if ch.Length != chunkSize {
			t.Fatalf("chunk %d length=%d, want %d", i, ch.Length, chunkSize)
		}
		if len(ch.SHA256) != 64 {
			t.Fatalf("chunk %d missing sha256: %q", i, ch.SHA256)
		}
	}
}

func TestImportFileChunkWithOptions_DeltaNoTruncateAndZeroPunch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "delta.ext4")
	const initialSize = 64 * 1024

	initData := bytes.Repeat([]byte("A"), initialSize)
	copy(initData[32*1024:], bytes.Repeat([]byte("B"), 32*1024))
	if err := os.WriteFile(path, initData, 0644); err != nil {
		t.Fatalf("write base: %v", err)
	}

	// Delta update middle 4 KiB without truncating surrounding bytes.
	patch := bytes.Repeat([]byte("C"), 4096)
	patchB64 := base64.StdEncoding.EncodeToString(patch)
	if err := ImportFileChunkWithOptions(path, 32*1024, initialSize, patchB64, false, false, false, false, len(patch)); err != nil {
		t.Fatalf("delta import: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after delta: %v", err)
	}
	if len(got) != initialSize {
		t.Fatalf("size=%d, want %d", len(got), initialSize)
	}
	if !bytes.Equal(got[:32*1024], bytes.Repeat([]byte("A"), 32*1024)) {
		t.Fatalf("prefix corrupted by non-truncating delta import")
	}
	if !bytes.Equal(got[32*1024:36*1024], patch) {
		t.Fatalf("patched slice mismatch")
	}
	if !bytes.Equal(got[36*1024:], bytes.Repeat([]byte("B"), initialSize-36*1024)) {
		t.Fatalf("suffix corrupted by non-truncating delta import")
	}

	// Zero-out [0..1024) without touching rest of file.
	if err := ImportFileChunkWithOptions(path, 0, initialSize, "", false, false, false, true, 1024); err != nil {
		t.Fatalf("write-zero import: %v", err)
	}
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after zero punch: %v", err)
	}
	if !bytes.Equal(got[:1024], make([]byte, 1024)) {
		t.Fatalf("expected [0..1024) zeroed")
	}
	if !bytes.Equal(got[1024:2048], bytes.Repeat([]byte("A"), 1024)) {
		t.Fatalf("bytes after zero range mutated unexpectedly")
	}

	// Resize cleanly to 32 KiB.
	if err := ImportFileChunkWithOptions(path, 0, 32*1024, "", false, false, true, true, 0); err != nil {
		t.Fatalf("resize import: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after resize: %v", err)
	}
	if fi.Size() != 32*1024 {
		t.Fatalf("resized size=%d, want %d", fi.Size(), 32*1024)
	}
}

func TestExportFileChunk_IncompressibleSkipsGzip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "random.bin")
	raw := make([]byte, 256*1024)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatalf("write random file: %v", err)
	}

	chunk, err := ExportFileChunk(path, 0, len(raw))
	if err != nil {
		t.Fatalf("ExportFileChunk: %v", err)
	}
	if chunk.Gzipped {
		t.Fatalf("expected incompressible random chunk to skip gzip")
	}
	if chunk.RawLength != len(raw) {
		t.Fatalf("raw_length=%d, want %d", chunk.RawLength, len(raw))
	}
	sum := sha256.Sum256(raw)
	wantHex := hex.EncodeToString(sum[:])
	if chunk.SHA256 != wantHex {
		t.Fatalf("sha256=%s, want %s", chunk.SHA256, wantHex)
	}
	decoded, err := base64.StdEncoding.DecodeString(chunk.Data)
	if err != nil {
		t.Fatalf("decode raw base64: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Fatalf("decoded raw payload mismatch")
	}
}

func TestAssignLocalNetworkForImportedVM_DiskOnlyRenewsMACAndTAP(t *testing.T) {
	store, err := db.NewStore(filepath.Join(t.TempDir(), "net-import.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "172.29.0.0/24"}, noopNetRunner{})
	if err != nil {
		t.Fatalf("network.NewManager: %v", err)
	}
	mgr := &Manager{store: store, netMgr: netMgr}

	importedVM := &db.VM{
		ID:         "vm-stopped-net",
		Status:     db.StatusStopped,
		IPAddress:  "172.25.0.11",
		MACAddress: "06:00:ac:19:00:0b",
		TAPDevice:  "mftap-old222",
	}
	if err := mgr.assignLocalNetworkForImportedVM(context.Background(), importedVM); err != nil {
		t.Fatalf("assignLocalNetworkForImportedVM: %v", err)
	}
	if importedVM.IPAddress == "172.25.0.11" || importedVM.IPAddress == "" {
		t.Fatalf("expected fresh subnet IP for imported VM, got %q", importedVM.IPAddress)
	}
	if importedVM.MACAddress == "06:00:ac:19:00:0b" || importedVM.MACAddress == "" {
		t.Fatalf("expected fresh MAC for imported VM, got %q", importedVM.MACAddress)
	}
	if importedVM.TAPDevice == "" || importedVM.TAPDevice == "mftap-old222" {
		t.Fatalf("expected fresh TAP for imported VM, got %q", importedVM.TAPDevice)
	}
}

func TestImportVMArtifactChunk_CanonicalRootfsAndSameSubnetTAPRenewal(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := db.NewStore(filepath.Join(tmpDir, "import.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	vmsDir := filepath.Join(tmpDir, "vms")
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: filepath.Join(tmpDir, "images"),
		VMsDir:        vmsDir,
	})
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	netMgr, err := network.NewManager(network.Config{
		SubnetCIDR: "172.30.0.0/24",
		BridgeIP:   "172.30.0.1/24",
	}, noopNetRunner{})
	if err != nil {
		t.Fatalf("network.NewManager: %v", err)
	}

	mgr := &Manager{
		store:   store,
		storMgr: storMgr,
		netMgr:  netMgr,
		vms:     make(map[string]*db.VM),
	}

	incoming := &db.VM{
		ID:         "vm-rootfstest",
		InternalID: "ins_rootfstest",
		Name:       "rootfstest",
		WorkerID:   "worker-src",
		Status:     db.StatusPaused,
		IPAddress:  "172.30.0.5",
		MACAddress: "06:00:ac:1e:00:05",
		TAPDevice:  "mftap-srctap",
	}
	metaJSON, err := json.Marshal(incoming)
	if err != nil {
		t.Fatalf("marshal incoming vm: %v", err)
	}

	payload := []byte("ext4")
	imported, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID:      "ins_rootfstest",
		Kind:      "disk",
		Offset:    0,
		TotalSize: int64(len(payload)),
		Data:      base64.StdEncoding.EncodeToString(payload),
		Finalize:  true,
		VM:        metaJSON,
	})
	if err != nil {
		t.Fatalf("ImportVMArtifactChunk: %v", err)
	}

	wantDisk := filepath.Join(vmsDir, "ins_rootfstest", "rootfs.ext4")
	if imported.DiskPath != wantDisk {
		t.Fatalf("imported.DiskPath = %q, want %q", imported.DiskPath, wantDisk)
	}
	gotBytes, err := os.ReadFile(wantDisk)
	if err != nil {
		t.Fatalf("read %s: %v", wantDisk, err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("rootfs bytes = %q, want %q", gotBytes, payload)
	}
	if _, err := os.Stat(filepath.Join(vmsDir, "ins_rootfstest", "disk.ext4")); !os.IsNotExist(err) {
		t.Fatalf("unexpected legacy disk.ext4 file created (err=%v)", err)
	}
	if imported.TAPDevice == "" || imported.TAPDevice == "mftap-srctap" {
		t.Fatalf("expected fresh local TAP even when sharing subnet, got %q", imported.TAPDevice)
	}
	if imported.WorkerID != "" || IsRemoteVM(imported) {
		t.Fatalf("expected imported VM to clear source WorkerID for local ownership, got %q", imported.WorkerID)
	}

	resolved, err := mgr.ArtifactPath(&db.VM{ID: "vm-rootfstest", InternalID: "ins_rootfstest"}, "disk")
	if err != nil {
		t.Fatalf("ArtifactPath: %v", err)
	}
	if resolved != wantDisk {
		t.Fatalf("ArtifactPath = %q, want %q", resolved, wantDisk)
	}
}

type noopNetRunner struct{}

func (noopNetRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, nil
}

type recordingNetRunner struct {
	mu   sync.Mutex
	cmds []string
}

func (r *recordingNetRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.cmds = append(r.cmds, strings.Join(append([]string{name}, args...), " "))
	r.mu.Unlock()
	return nil, nil
}

func (r *recordingNetRunner) hasCmd(substr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.cmds {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func (r *recordingNetRunner) reset() {
	r.mu.Lock()
	r.cmds = nil
	r.mu.Unlock()
}

func TestReconcileAndPrune_SkipsTAPDuringActiveResumeOrStart(t *testing.T) {
	store, err := db.NewStore(filepath.Join(t.TempDir(), "reconcile.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	runner := &recordingNetRunner{}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "10.92.0.0/24"}, runner)
	if err != nil {
		t.Fatalf("network.NewManager: %v", err)
	}
	mgr := NewManager(Config{}, store, netMgr, nil)

	pausedVM := &db.VM{
		ID:        "vm-resume-tap",
		Name:      "resume-tap",
		Status:    db.StatusPaused,
		TAPDevice: "mftap-resuming1",
	}
	if err := store.SaveVM(context.Background(), pausedVM); err != nil {
		t.Fatalf("SaveVM: %v", err)
	}

	release := mgr.markTAPInUse(pausedVM.TAPDevice)
	if _, err := mgr.ReconcileAndPrune(context.Background()); err != nil {
		t.Fatalf("ReconcileAndPrune while in-use: %v", err)
	}
	if runner.hasCmd("ip link del dev mftap-resuming1") {
		t.Fatalf("expected ReconcileAndPrune to preserve active TAP during resume/start")
	}

	release()
	runner.reset()
	if _, err := mgr.ReconcileAndPrune(context.Background()); err != nil {
		t.Fatalf("ReconcileAndPrune after release: %v", err)
	}
	if !runner.hasCmd("ip link del dev mftap-resuming1") {
		t.Fatalf("expected ReconcileAndPrune to prune paused VM TAP after release")
	}
}

func TestImportVMArtifactChunk_ConfigConsistencyAndSnapshotClearing(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := db.NewStore(filepath.Join(tmpDir, "cfg-import.db"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()

	vmsDir := filepath.Join(tmpDir, "vms")
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: filepath.Join(tmpDir, "images"),
		VMsDir:        vmsDir,
	})
	if err != nil {
		t.Fatalf("storage.NewManager: %v", err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "172.31.0.0/24", BridgeIP: "172.31.0.1/24"}, noopNetRunner{})
	if err != nil {
		t.Fatalf("network.NewManager: %v", err)
	}
	mgr := NewManager(Config{}, store, netMgr, storMgr)

	// Reject snapshot/mem artifacts under disk-only migration.
	if _, err := mgr.ArtifactPath(&db.VM{ID: "vm-cfg", InternalID: "ins_cfg"}, "snapshot"); err == nil {
		t.Fatalf("expected ArtifactPath(snapshot) to fail in disk-only mode")
	}
	if _, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID: "ins_cfg",
		Kind: "mem",
	}); err == nil {
		t.Fatalf("expected ImportVMArtifactChunk(mem) to fail in disk-only mode")
	}

	incoming := &db.VM{
		ID:                 "vm-cfg",
		InternalID:         "ins_cfg",
		Name:               "cfg-box",
		WorkerID:           "wrk-src",
		Status:             db.StatusPaused,
		DesiredRunning:     true,
		VCPUs:              4,
		MemoryMB:           2048,
		DiskMB:             10240,
		Description:        "preserved desc",
		StartupScript:      "#!/bin/bash\necho booted\n",
		Protected:          true,
		SSHPasswordEnabled: true,
		PublicIPEnabled:    true,
		NetworkIsolation:   db.NetworkIsolationIsolated,
		SnapshotPath:       "/stale/vm.state",
		MemFilePath:        "/stale/vm.mem",
		AutoHibernated:     true,
		HibernateReason:    "idle",
	}
	metaJSON, err := json.Marshal(incoming)
	if err != nil {
		t.Fatal(err)
	}

	payload := []byte("disk-bytes")
	imported, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID:      "ins_cfg",
		Kind:      "disk",
		Offset:    0,
		TotalSize: int64(len(payload)),
		Data:      base64.StdEncoding.EncodeToString(payload),
		Finalize:  true,
		VM:        metaJSON,
	})
	if err != nil {
		t.Fatalf("ImportVMArtifactChunk: %v", err)
	}
	if imported.Status != db.StatusStopped || imported.DesiredRunning {
		t.Fatalf("expected stopped & DesiredRunning=false after disk import, got status=%s desired=%v", imported.Status, imported.DesiredRunning)
	}
	if imported.SnapshotPath != "" || imported.MemFilePath != "" || imported.AutoHibernated || imported.HibernateReason != "" {
		t.Fatalf("expected snapshot & hibernate fields cleared, got %+v", imported)
	}
	if imported.StartupScript != incoming.StartupScript || imported.Description != incoming.Description || !imported.Protected || !imported.SSHPasswordEnabled {
		t.Fatalf("expected config fields preserved on import, got %+v", imported)
	}
}

func TestImportFileChunkWithSHA256_RejectsCorruptChunk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.ext4")
	payload := []byte("valid-chunk-data")
	goodSum := sha256.Sum256(payload)
	b64 := base64.StdEncoding.EncodeToString(payload)

	if err := ImportFileChunkWithSHA256(path, 0, int64(len(payload)), b64, false, true, false, false, len(payload), hex.EncodeToString(goodSum[:])); err != nil {
		t.Fatalf("valid sha256 import failed: %v", err)
	}
	badErr := ImportFileChunkWithSHA256(path, 0, int64(len(payload)), b64, false, false, false, false, len(payload), strings.Repeat("0", 64))
	if badErr == nil || !strings.Contains(badErr.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", badErr)
	}
}

func TestScanBaseImageMap_CachesAndSeedsCOWDiskWithDelta(t *testing.T) {
	tmpDir := t.TempDir()
	imagesDir := filepath.Join(tmpDir, "images")
	vmsDir := filepath.Join(tmpDir, "vms")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const chunkSz = 4096
	basePath := filepath.Join(imagesDir, "ubuntu-24.04.ext4")
	baseBytes := make([]byte, chunkSz*3)
	copy(baseBytes[0:], []byte("BASE-CHUNK-0-TO-BE-ZEROED"))
	copy(baseBytes[chunkSz:], []byte("BASE-CHUNK-1-UNCHANGED"))
	copy(baseBytes[chunkSz*2:], []byte("BASE-CHUNK-2-MODIFIED"))
	if err := os.WriteFile(basePath, baseBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := db.NewStore(filepath.Join(tmpDir, "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        vmsDir,
		DefaultRootfs: "ubuntu-24.04.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "172.28.0.0/24", BridgeIP: "172.28.0.1/24"}, noopNetRunner{})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(Config{}, store, netMgr, storMgr)

	m1, err := mgr.ScanBaseImageMap(context.Background(), "", chunkSz, true)
	if err != nil {
		t.Fatalf("ScanBaseImageMap: %v", err)
	}
	if len(m1.Chunks) != 3 {
		t.Fatalf("expected 3 non-zero base chunks, got %d", len(m1.Chunks))
	}
	m2, err := mgr.ScanBaseImageMap(context.Background(), "", chunkSz, true)
	if err != nil || len(m2.Chunks) != 3 || m2.Chunks[1].SHA256 != m1.Chunks[1].SHA256 {
		t.Fatalf("expected identical cached base image map, got err=%v", err)
	}

	// Seed target VM disk via COW from base image and extend to 4 chunks.
	totalSize := int64(chunkSz * 4)
	if _, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID:          "ins_seed",
		Kind:          "disk",
		TotalSize:     totalSize,
		Init:          true,
		SeedBaseImage: true,
	}); err != nil {
		t.Fatalf("seed Init: %v", err)
	}

	// Punch hole on chunk 0 and overwrite chunk 2.
	if _, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID:       "ins_seed",
		Kind:       "disk",
		Offset:     0,
		TotalSize:  totalSize,
		NoTruncate: true,
		WriteZero:  true,
		RawLength:  chunkSz,
	}); err != nil {
		t.Fatalf("punch hole: %v", err)
	}

	deltaChunk := make([]byte, chunkSz)
	copy(deltaChunk, []byte("DELTA-CHUNK-2-NEW-DATA"))
	deltaSum := sha256.Sum256(deltaChunk)
	if _, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID:       "ins_seed",
		Kind:       "disk",
		Offset:     int64(chunkSz * 2),
		TotalSize:  totalSize,
		Data:       base64.StdEncoding.EncodeToString(deltaChunk),
		SHA256:     hex.EncodeToString(deltaSum[:]),
		NoTruncate: true,
		RawLength:  chunkSz,
	}); err != nil {
		t.Fatalf("delta write: %v", err)
	}

	metaJSON, _ := json.Marshal(&db.VM{ID: "vm-seed", InternalID: "ins_seed", Name: "seed-vm", DiskMB: 16})
	finalVM, err := mgr.ImportVMArtifactChunk(context.Background(), api.WorkerVMImportDiskRequest{
		VMID:       "ins_seed",
		Kind:       "disk",
		NoTruncate: true,
		Finalize:   true,
		VM:         metaJSON,
	})
	if err != nil {
		t.Fatalf("finalize seeded import: %v", err)
	}
	got, err := os.ReadFile(finalVM.DiskPath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(got)) != totalSize {
		t.Fatalf("seeded disk size=%d, want %d", len(got), totalSize)
	}
	if !bytes.Equal(got[:chunkSz], make([]byte, chunkSz)) {
		t.Fatalf("expected chunk 0 to be zeroed via hole punch")
	}
	if !bytes.HasPrefix(got[chunkSz:chunkSz*2], []byte("BASE-CHUNK-1-UNCHANGED")) {
		t.Fatalf("expected chunk 1 to retain seeded base image bytes")
	}
	if !bytes.Equal(got[chunkSz*2:chunkSz*3], deltaChunk) {
		t.Fatalf("expected chunk 2 to have overwritten delta bytes")
	}
}
