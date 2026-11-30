package vm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
)

const defaultMigrationChunkSize = 4 * 1024 * 1024 // 4 MiB

var (
	migrationBufPool = sync.Pool{
		New: func() interface{} {
			b := make([]byte, defaultMigrationChunkSize)
			return &b
		},
	}
	migrationGzipPool = sync.Pool{
		New: func() interface{} {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return w
		},
	}
)

func getChunkBuffer(size int) ([]byte, func()) {
	if size <= defaultMigrationChunkSize {
		ptr := migrationBufPool.Get().(*[]byte)
		return (*ptr)[:size], func() { migrationBufPool.Put(ptr) }
	}
	return make([]byte, size), func() {}
}

func writeZeroRange(f *os.File, offset, length int64) error {
	remaining := length
	pos := offset
	for remaining > 0 {
		n := remaining
		if n > int64(len(zeroBlock)) {
			n = int64(len(zeroBlock))
		}
		if _, err := f.WriteAt(zeroBlock[:n], pos); err != nil {
			return fmt.Errorf("zero %s at %d: %w", f.Name(), pos, err)
		}
		pos += n
		remaining -= n
	}
	return nil
}

func validateSafeVMKey(key string) error {
	if key == "" {
		return fmt.Errorf("vm_id is required")
	}
	if key == "." || key == ".." {
		return fmt.Errorf("invalid vm_id %q", key)
	}
	if strings.ContainsAny(key, "/\\\x00") || strings.Contains(key, "..") {
		return fmt.Errorf("invalid vm_id %q: path traversal not allowed", key)
	}
	for _, r := range key {
		safe := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.'
		if !safe {
			return fmt.Errorf("invalid vm_id %q: unsupported character %q", key, r)
		}
	}
	if filepath.Base(key) != key {
		return fmt.Errorf("invalid vm_id %q", key)
	}
	return nil
}

func verifyPathInsideVMsDir(vmsDir, targetPath string) error {
	if strings.TrimSpace(vmsDir) == "" {
		return fmt.Errorf("vms directory not configured")
	}
	absVMsDir, err := filepath.Abs(vmsDir)
	if err != nil {
		return fmt.Errorf("resolve vms dir: %w", err)
	}
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("resolve target path: %w", err)
	}
	absTargetDir := filepath.Dir(absTarget)
	relDir, err := filepath.Rel(absVMsDir, absTargetDir)
	if err != nil {
		return fmt.Errorf("validate target dir: %w", err)
	}
	if relDir == "." || relDir == ".." || strings.HasPrefix(relDir, "..") {
		return fmt.Errorf("path traversal rejected: target dir %q escapes vms dir", absTargetDir)
	}
	relFile, err := filepath.Rel(absVMsDir, absTarget)
	if err != nil {
		return fmt.Errorf("validate target file: %w", err)
	}
	if relFile == "." || relFile == ".." || strings.HasPrefix(relFile, "..") {
		return fmt.Errorf("path traversal rejected: target file %q escapes vms dir", absTarget)
	}
	return nil
}

// ArtifactPath returns the local path for kind ("disk", "snapshot", "mem") on vm.
func (m *Manager) ArtifactPath(vm *db.VM, kind string) (string, error) {
	if vm == nil {
		return "", fmt.Errorf("vm is nil")
	}
	vmKey := vm.InternalID
	if vmKey == "" {
		vmKey = vm.ID
	}
	if vmKey != "" {
		if err := validateSafeVMKey(vmKey); err != nil {
			return "", err
		}
	}
	var resolved string
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "disk":
		if vm.DiskPath != "" {
			resolved = vm.DiskPath
		} else if m.storMgr != nil && vmKey != "" {
			vmDir := m.storMgr.GetVMDir(vmKey)
			resolved = filepath.Join(vmDir, "rootfs.ext4")
			if _, err := os.Stat(resolved); os.IsNotExist(err) {
				legacy := filepath.Join(vmDir, "disk.ext4")
				if _, lerr := os.Stat(legacy); lerr == nil {
					resolved = legacy
				}
			}
		} else {
			return "", fmt.Errorf("vm %s has no disk path", vm.ID)
		}
	case "snapshot":
		if vm.SnapshotPath != "" {
			resolved = vm.SnapshotPath
		} else if m.storMgr != nil && vmKey != "" {
			snapPath, _ := m.storMgr.GetSnapshotPaths(vmKey)
			resolved = snapPath
		} else {
			return "", fmt.Errorf("vm %s has no snapshot path", vm.ID)
		}
	case "mem":
		if vm.MemFilePath != "" {
			resolved = vm.MemFilePath
		} else if m.storMgr != nil && vmKey != "" {
			_, memPath := m.storMgr.GetSnapshotPaths(vmKey)
			resolved = memPath
		} else {
			return "", fmt.Errorf("vm %s has no memory file path", vm.ID)
		}
	default:
		return "", fmt.Errorf("unsupported artifact kind %q", kind)
	}
	if m.storMgr != nil {
		if err := verifyPathInsideVMsDir(m.storMgr.GetConfig().VMsDir, resolved); err != nil {
			return "", err
		}
	}
	return resolved, nil
}

func (m *Manager) targetArtifactPath(vmKey, kind string) (string, error) {
	if m.storMgr == nil {
		return "", fmt.Errorf("storage manager not configured")
	}
	if err := validateSafeVMKey(vmKey); err != nil {
		return "", err
	}
	vmDir := m.storMgr.GetVMDir(vmKey)
	snapPath, memPath := m.storMgr.GetSnapshotPaths(vmKey)
	var targetPath string
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "disk":
		targetPath = filepath.Join(vmDir, "rootfs.ext4")
	case "snapshot":
		targetPath = snapPath
	case "mem":
		targetPath = memPath
	default:
		return "", fmt.Errorf("unsupported artifact kind %q", kind)
	}
	if err := verifyPathInsideVMsDir(m.storMgr.GetConfig().VMsDir, targetPath); err != nil {
		return "", err
	}
	return targetPath, nil
}

// ScanVMArtifactMap scans a local VM artifact and returns its non-zero chunk extents and optional SHA-256 hashes.
func (m *Manager) ScanVMArtifactMap(ctx context.Context, vmID, kind string, chunkSize int, includeHashes bool) (*api.WorkerVMArtifactMapResponse, error) {
	if err := validateSafeVMKey(vmID); err != nil {
		return nil, err
	}
	vm, err := m.GetVM(ctx, vmID)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return nil, fmt.Errorf("vm %s not found", vmID)
	}
	path, err := m.ArtifactPath(vm, kind)
	if err != nil {
		return nil, err
	}
	return ScanFileDataChunks(path, chunkSize, includeHashes)
}

// ScanFileDataChunks scans path using SEEK_DATA where supported and returns all non-zero chunks.
func ScanFileDataChunks(path string, chunkSize int, includeHashes bool) (*api.WorkerVMArtifactMapResponse, error) {
	if chunkSize <= 0 {
		chunkSize = defaultMigrationChunkSize
	}
	if chunkSize > 16*1024*1024 {
		chunkSize = 16 * 1024 * 1024
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	totalSize := fi.Size()
	resp := &api.WorkerVMArtifactMapResponse{
		TotalSize: totalSize,
		ChunkSize: chunkSize,
		Chunks:    []api.MigrationChunkSpec{},
	}
	if totalSize == 0 {
		return resp, nil
	}

	buf, releaseBuf := getChunkBuffer(chunkSize)
	defer releaseBuf()

	var offset int64
	chunkSz64 := int64(chunkSize)
	for offset < totalSize {
		dataPos, eof, seekErr := seekFileData(f, offset)
		if seekErr != nil {
			return nil, fmt.Errorf("seek data %s at %d: %w", path, offset, seekErr)
		}
		if eof || dataPos >= totalSize {
			break
		}
		// Align dataPos down to chunk boundary so chunk offsets match ExportFileChunk offsets.
		aligned := (dataPos / chunkSz64) * chunkSz64
		if aligned > offset {
			offset = aligned
		}

		toRead := chunkSz64
		if offset+toRead > totalSize {
			toRead = totalSize - offset
		}
		n, readErr := f.ReadAt(buf[:toRead], offset)
		if readErr != nil && readErr != io.EOF {
			return nil, fmt.Errorf("read %s at %d: %w", path, offset, readErr)
		}
		if n <= 0 {
			break
		}
		slice := buf[:n]
		if !isAllZero(slice) {
			spec := api.MigrationChunkSpec{
				Offset: offset,
				Length: n,
			}
			if includeHashes {
				sum := sha256.Sum256(slice)
				spec.SHA256 = hex.EncodeToString(sum[:])
			}
			resp.Chunks = append(resp.Chunks, spec)
		}
		offset += int64(n)
	}

	return resp, nil
}

// ExportVMArtifactChunk reads a chunk from a VM's local disk or snapshot file, gzips it, and returns base64 data.
func (m *Manager) ExportVMArtifactChunk(ctx context.Context, vmID, kind string, offset int64, length int) (*api.WorkerVMExportDiskResponse, error) {
	if err := validateSafeVMKey(vmID); err != nil {
		return nil, err
	}
	vm, err := m.GetVM(ctx, vmID)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return nil, fmt.Errorf("vm %s not found", vmID)
	}
	path, err := m.ArtifactPath(vm, kind)
	if err != nil {
		return nil, err
	}
	return ExportFileChunk(path, offset, length)
}

// ExportFileChunk reads up to length bytes at offset from path, compresses with gzip when beneficial, and base64 encodes them.
func ExportFileChunk(path string, offset int64, length int) (*api.WorkerVMExportDiskResponse, error) {
	if offset < 0 {
		offset = 0
	}
	if length <= 0 {
		length = defaultMigrationChunkSize
	}
	if length > 16*1024*1024 {
		length = 16 * 1024 * 1024
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	totalSize := fi.Size()
	if offset >= totalSize {
		return &api.WorkerVMExportDiskResponse{
			Offset:    offset,
			RawLength: 0,
			TotalSize: totalSize,
			Data:      "",
			EOF:       true,
			Gzipped:   true,
		}, nil
	}

	toRead := int64(length)
	if offset+toRead > totalSize {
		toRead = totalSize - offset
	}
	buf, releaseBuf := getChunkBuffer(int(toRead))
	defer releaseBuf()

	n, err := f.ReadAt(buf, offset)
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("read %s at %d: %w", path, offset, err)
	}
	buf = buf[:n]
	if isAllZero(buf) {
		return &api.WorkerVMExportDiskResponse{
			Offset:    offset,
			RawLength: n,
			TotalSize: totalSize,
			Data:      "",
			EOF:       offset+int64(n) >= totalSize,
			Gzipped:   false,
		}, nil
	}

	sum := sha256.Sum256(buf)
	hashHex := hex.EncodeToString(sum[:])

	var gzBuf bytes.Buffer
	gw := migrationGzipPool.Get().(*gzip.Writer)
	gw.Reset(&gzBuf)
	if _, err := gw.Write(buf); err != nil {
		_ = gw.Close()
		gw.Reset(io.Discard)
		migrationGzipPool.Put(gw)
		return nil, err
	}
	if err := gw.Close(); err != nil {
		gw.Reset(io.Discard)
		migrationGzipPool.Put(gw)
		return nil, err
	}
	gw.Reset(io.Discard)
	migrationGzipPool.Put(gw)

	payload := gzBuf.Bytes()
	gzipped := true
	if len(payload) >= len(buf) {
		// Incompressible chunk: skip gzip inflation and save decompression CPU on target.
		payload = buf
		gzipped = false
	}

	return &api.WorkerVMExportDiskResponse{
		Offset:    offset,
		RawLength: n,
		TotalSize: totalSize,
		Data:      base64.StdEncoding.EncodeToString(payload),
		EOF:       offset+int64(n) >= totalSize,
		Gzipped:   gzipped,
		SHA256:    hashHex,
	}, nil
}

// ImportFileChunk decodes (and optionally gunzips) a chunk and writes non-zero bytes at offset, preserving sparseness.
func ImportFileChunk(path string, offset, totalSize int64, dataB64 string, gzipped bool) error {
	return ImportFileChunkWithOptions(path, offset, totalSize, dataB64, gzipped, offset == 0, false, false, 0)
}

// ImportFileChunkWithOptions writes or clears an artifact chunk with explicit truncation/resize/hole-punching flags.
func ImportFileChunkWithOptions(path string, offset, totalSize int64, dataB64 string, gzipped, truncate, resize, writeZero bool, rawLength int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	flags := os.O_CREATE | os.O_RDWR
	if truncate {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0644)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	if (truncate || resize) && totalSize >= 0 {
		if err := f.Truncate(totalSize); err != nil {
			return fmt.Errorf("truncate %s to %d: %w", path, totalSize, err)
		}
	}

	if writeZero && rawLength > 0 {
		if err := punchFileHole(f, offset, int64(rawLength)); err != nil {
			return err
		}
	}

	if dataB64 == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil {
		return fmt.Errorf("decode chunk base64: %w", err)
	}
	if gzipped {
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("gzip open: %w", err)
		}
		decompressed, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			return fmt.Errorf("gzip read: %w", err)
		}
		raw = decompressed
	}
	if len(raw) == 0 || isAllZero(raw) {
		if !truncate && rawLength > 0 {
			return punchFileHole(f, offset, int64(rawLength))
		}
		return nil
	}
	if _, err := f.WriteAt(raw, offset); err != nil {
		return fmt.Errorf("write %s at %d: %w", path, offset, err)
	}
	return nil
}

var zeroBlock [64 * 1024]byte

func isAllZero(b []byte) bool {
	for len(b) > 0 {
		n := len(b)
		if n > len(zeroBlock) {
			n = len(zeroBlock)
		}
		if !bytes.Equal(b[:n], zeroBlock[:n]) {
			return false
		}
		b = b[n:]
	}
	return true
}

// ImportVMArtifactChunk writes an incoming VM disk/snapshot chunk to local storage and, when Finalize is set,
// provisions local network metadata and saves the VM record in this Manager's store.
func (m *Manager) ImportVMArtifactChunk(ctx context.Context, req api.WorkerVMImportDiskRequest) (*db.VM, error) {
	if err := validateSafeVMKey(req.VMID); err != nil {
		return nil, err
	}
	var incoming *db.VM
	if len(req.VM) > 0 {
		var parsed db.VM
		if err := json.Unmarshal(req.VM, &parsed); err != nil {
			return nil, fmt.Errorf("invalid vm metadata: %w", err)
		}
		if parsed.InternalID != "" {
			if err := validateSafeVMKey(parsed.InternalID); err != nil {
				return nil, err
			}
		}
		if parsed.ID != "" {
			if err := validateSafeVMKey(parsed.ID); err != nil {
				return nil, err
			}
		}
		incoming = &parsed
	}

	existing, _ := m.GetVM(ctx, req.VMID)
	vmKey := req.VMID
	if existing != nil && existing.InternalID != "" {
		vmKey = existing.InternalID
	} else if incoming != nil && incoming.InternalID != "" {
		vmKey = incoming.InternalID
	}
	if err := validateSafeVMKey(vmKey); err != nil {
		return nil, err
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = "disk"
	}
	targetPath, err := m.targetArtifactPath(vmKey, kind)
	if err != nil {
		return nil, err
	}

	truncate := req.Init || (req.Offset == 0 && !req.NoTruncate)
	if truncate && kind == "disk" && req.TotalSize > 0 {
		// Check local disk capacity before writing a new migrated disk.
		reqMB := req.TotalSize / (1024 * 1024)
		if reqMB <= 0 && incoming != nil && incoming.DiskMB > 0 {
			reqMB = int64(incoming.DiskMB)
		}
		if err := m.WithDiskLock(func() error {
			return m.CheckDiskCapacity(ctx, reqMB, 0)
		}); err != nil {
			return nil, err
		}
	}

	if req.Init || req.Resize || req.WriteZero || req.Data != "" || (req.Offset == 0 && !req.NoTruncate && req.TotalSize >= 0) {
		if err := ImportFileChunkWithOptions(targetPath, req.Offset, req.TotalSize, req.Data, req.Gzipped, truncate, req.Resize, req.WriteZero, req.RawLength); err != nil {
			return nil, err
		}
	}

	if !req.Finalize {
		return existing, nil
	}

	vm := existing
	if vm == nil {
		if incoming == nil {
			return nil, fmt.Errorf("vm metadata is required when finalizing import")
		}
		cp := *incoming
		// Clear the source host's TAP device so newly imported VMs allocate a fresh
		// local TAP even when source and target share a subnet.
		cp.TAPDevice = ""
		vm = &cp
	} else if incoming != nil {
		// Refresh fields from incoming snapshot while keeping local paths/network if desired.
		if incoming.Name != "" {
			vm.Name = incoming.Name
		}
		if incoming.OwnerID != "" {
			vm.OwnerID = incoming.OwnerID
		}
		if incoming.PoolID != "" {
			vm.PoolID = incoming.PoolID
		}
		if incoming.VCPUs > 0 {
			vm.VCPUs = incoming.VCPUs
		}
		if incoming.MemoryMB > 0 {
			vm.MemoryMB = incoming.MemoryMB
		}
		if incoming.DiskMB > 0 {
			vm.DiskMB = incoming.DiskMB
		}
		vm.Description = incoming.Description
		vm.Protected = incoming.Protected
		vm.SSHPublicKey = incoming.SSHPublicKey
		vm.SSHKeyName = incoming.SSHKeyName
		vm.SSHPasswordEnabled = incoming.SSHPasswordEnabled
		vm.PublicIPEnabled = incoming.PublicIPEnabled
		vm.NetworkIsolation = incoming.NetworkIsolation
		vm.Status = incoming.Status
	}

	if vm.InternalID == "" {
		vm.InternalID = vmKey
	}
	if vm.ID == "" {
		vm.ID = req.VMID
	}
	if vm.Status == "" || vm.Status.IsActiveRunning() {
		vm.Status = db.StatusStopped
	}
	vm.ClearPendingMigration()
	// Clear source ownership so the target worker manages this imported VM locally.
	vm.WorkerID = ""
	vm.DesiredRunning = false
	vm.PID = 0
	vm.SocketPath = ""
	if m.storMgr != nil {
		vm.DiskPath, _ = m.targetArtifactPath(vmKey, "disk")
		vm.KernelPath = m.storMgr.GetBaseKernelPath()
		vm.RootfsPath = m.storMgr.GetBaseRootfsPath()
		vm.SSHKeyPath = m.storMgr.GetSSHKeyPath()
		if vm.Status == db.StatusPaused {
			snapPath, memPath := m.storMgr.GetSnapshotPaths(vmKey)
			if _, err := os.Stat(snapPath); err == nil {
				vm.SnapshotPath = snapPath
			}
			if _, err := os.Stat(memPath); err == nil {
				vm.MemFilePath = memPath
			}
		} else {
			vm.SnapshotPath = ""
			vm.MemFilePath = ""
		}
	}

	// Allocate local network IP/MAC/TAP on this node's subnet.
	if err := m.assignLocalNetworkForImportedVM(ctx, vm); err != nil {
		return nil, err
	}

	vm.UpdatedAt = time.Now().UTC()
	if vm.CreatedAt.IsZero() {
		vm.CreatedAt = vm.UpdatedAt
	}
	if err := m.saveVMRecord(ctx, vm); err != nil {
		return nil, err
	}
	return vm, nil
}

func (m *Manager) assignLocalNetworkForImportedVM(ctx context.Context, vm *db.VM) error {
	if m.netMgr == nil || m.store == nil {
		return nil
	}
	usedIPs, err := m.store.GetAllocatedIPs(ctx)
	if err != nil {
		return err
	}
	if gw := m.netMgr.GetGatewayIP(); gw != "" {
		usedIPs[gw] = true
	}
	cfg := m.netMgr.GetConfig()
	if cfg.BridgeIP != "" {
		if bIP, _, err := net.ParseCIDR(cfg.BridgeIP); err == nil {
			usedIPs[bIP.String()] = true
		}
	}

	// Check if vm already has an IP valid for this node's subnet and unused by another VM.
	needNewIP := vm.IPAddress == "" || vm.IPAddress == "dhcp" || usedIPs[vm.IPAddress]
	if !needNewIP {
		if err := m.netMgr.ValidateIP(vm.IPAddress, usedIPs); err != nil {
			needNewIP = true
		}
	}
	if needNewIP {
		ip, mac, err := m.netMgr.AllocateIP(usedIPs)
		if err != nil {
			return fmt.Errorf("allocate local ip for imported vm: %w", err)
		}
		vm.IPAddress = ip
		// Firecracker snapshots bake the virtio-net MAC address into device state,
		// so preserve MACAddress for paused sandboxes to keep host anti-spoof rules valid.
		if vm.Status != db.StatusPaused || vm.MACAddress == "" {
			vm.MACAddress = mac
		}
		// Allocate a fresh TAP name on the target node to avoid host TAP collisions
		// while SnapshotLoad network_overrides bind eth0 to this new TAP on resume.
		vm.TAPDevice = ""
	} else if vm.MACAddress == "" {
		vm.MACAddress = network.GenerateMAC(net.ParseIP(vm.IPAddress))
	}

	if vm.PublicIPEnabled {
		vm.PublicIP = vm.IPAddress
	} else {
		vm.PublicIP = ""
	}
	if vm.TAPDevice == "" {
		short := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
		vm.TAPDevice = fmt.Sprintf("mftap-%s", short)
	}
	return nil
}
