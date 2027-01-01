package nodeagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/nodelink"
)

const (
	// DiskTransferModePush streams sparse SHA-256 chunks from the caller into
	// <stateDir>/sandboxes/<id>/rootfs.migrating, atomically renaming to rootfs.ext4.
	DiskTransferModePush byte = 1
	// DiskTransferModePull streams sparse SHA-256 chunks from
	// <stateDir>/sandboxes/<id>/rootfs.ext4 to the caller.
	DiskTransferModePull byte = 2
	// DiskTransferModeCleanup synchronously stops and deletes the local
	// runtime and host state for a migrated sandbox before returning an ACK.
	DiskTransferModeCleanup byte = 3

	diskTransferAckOK    byte = 0
	diskTransferAckError byte = 1

	// DiskTransferPullStatus* prefix byte sent on DiskTransferModePull responses
	// so errors are never confused with a 0-byte diskless container EOF.
	DiskTransferPullStatusData   byte = 0
	DiskTransferPullStatusNoDisk byte = 1
	DiskTransferPullStatusError  byte = 2

	maxDiskTransferChunkSize = 16 * 1024 * 1024 // 16 MiB
	defaultDiskChunkSize     = 1024 * 1024      // 1 MiB
	maxExecStdinBytes        = 16 * 1024 * 1024 // 16 MiB
	tunnelDialTimeout        = 10 * time.Second
)

func (a *Agent) registerStreamHandlers() {
	a.client.HandleStream(nodelink.StreamExec, a.handleExecStream)
	a.client.HandleStream(nodelink.StreamConsole, a.handleConsoleStream)
	a.client.HandleStream(nodelink.StreamTunnel, a.handleTunnelStream)
	a.client.HandleStream(nodelink.StreamDiskTransfer, a.handleDiskTransferStream)
}

func (a *Agent) authorizeTunnelEndpoints(_ context.Context, sandboxID string) ([]string, error) {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()

	var ips []string
	for _, ep := range a.endpoints {
		if ep.IsDeleting() {
			continue
		}
		if ep.Spec.SandboxID == sandboxID && ep.Spec.NodeID == a.Config.NodeID && ep.Spec.IP != "" {
			ips = append(ips, ep.Spec.IP)
		}
	}
	return ips, nil
}

func (a *Agent) resolveSandboxRuntime(ctx context.Context, sandboxID string) (cri.Runtime, error) {
	a.cacheMu.RLock()
	sbx, ok := a.sandboxes[sandboxID]
	a.cacheMu.RUnlock()
	if ok && sbx.Spec.Runtime != "" {
		if rt, exists := a.CRI.Get(sbx.Spec.Runtime); exists {
			return rt, nil
		}
	}
	for _, rt := range a.CRI.List() {
		if _, err := rt.Status(ctx, sandboxID); err == nil {
			return rt, nil
		}
	}
	return nil, fmt.Errorf("%w: sandbox %s", cri.ErrNotFound, sandboxID)
}

const (
	maxExecFrameChunkSize = 64 * 1024 // 64 KiB
)

func (a *Agent) handleExecStream(ctx context.Context, hdr nodelink.StreamHeader, stream net.Conn) {
	defer stream.Close()

	rt, err := a.resolveSandboxRuntime(ctx, hdr.SandboxID)
	if err != nil {
		_ = nodelink.WriteErrorFrame(stream, err.Error())
		return
	}

	spec := cri.ExecSpec{
		Cmd:     hdr.Command,
		User:    hdr.User,
		WorkDir: hdr.WorkDir,
		Env:     hdr.Env,
		TTY:     hdr.TTY,
		Rows:    hdr.Rows,
		Cols:    hdr.Cols,
	}

	if !hdr.TTY {
		var stdinBuf bytes.Buffer
		for {
			typ, payload, err := nodelink.ReadFrame(stream)
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				_ = nodelink.WriteErrorFrame(stream, fmt.Sprintf("read exec stdin frame: %v", err))
				return
			}
			if typ == nodelink.FrameStdin {
				if len(payload) == 0 {
					break
				}
				if stdinBuf.Len()+len(payload) > maxExecStdinBytes {
					_ = nodelink.WriteErrorFrame(stream, fmt.Sprintf("exec stdin exceeds limit of %d bytes", maxExecStdinBytes))
					return
				}
				_, _ = stdinBuf.Write(payload)
			}
		}
		spec.Stdin = stdinBuf.Bytes()

		res, err := rt.Exec(ctx, hdr.SandboxID, spec)
		if err != nil {
			_ = nodelink.WriteErrorFrame(stream, err.Error())
			return
		}
		if err := writeChunkedFrames(stream, nodelink.FrameStdout, res.Stdout); err != nil {
			return
		}
		if err := writeChunkedFrames(stream, nodelink.FrameStderr, res.Stderr); err != nil {
			return
		}
		_ = nodelink.WriteExitFrame(stream, int32(res.ExitCode))
		return
	}

	pipe := newNodelinkFramePipe(stream, nil)
	if err := rt.ExecStream(ctx, hdr.SandboxID, spec, pipe); err != nil && !errors.Is(err, io.EOF) {
		_ = pipe.writeError(err.Error())
		return
	}
	_ = pipe.Close()
}

func (a *Agent) handleConsoleStream(ctx context.Context, hdr nodelink.StreamHeader, stream net.Conn) {
	defer stream.Close()

	rt, err := a.resolveSandboxRuntime(ctx, hdr.SandboxID)
	if err != nil {
		_ = nodelink.WriteErrorFrame(stream, err.Error())
		return
	}

	rows, cols := hdr.Rows, hdr.Cols
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	pipe := newNodelinkFramePipe(stream, nil)
	if err := rt.Console(ctx, hdr.SandboxID, rows, cols, pipe); err != nil && !errors.Is(err, io.EOF) {
		_ = pipe.writeError(err.Error())
		return
	}
	_ = pipe.Close()
}

func writeChunkedFrames(w io.Writer, typ nodelink.FrameType, data []byte) error {
	for len(data) > 0 {
		n := len(data)
		if n > maxExecFrameChunkSize {
			n = maxExecFrameChunkSize
		}
		if err := nodelink.WriteFrame(w, typ, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// nodelinkFramePipe adapts a nodelink binary framed net.Conn into a raw
// io.ReadWriteCloser for TTY ExecStream and Console runtime sessions.
type nodelinkFramePipe struct {
	conn net.Conn

	resizeMu sync.RWMutex
	onResize func(rows, cols uint16)

	readMu  sync.Mutex
	readBuf []byte

	writeMu sync.Mutex
	done    bool
}

var _ cri.ResizeHandlerSetter = (*nodelinkFramePipe)(nil)

func newNodelinkFramePipe(conn net.Conn, onResize func(rows, cols uint16)) *nodelinkFramePipe {
	return &nodelinkFramePipe{
		conn:     conn,
		onResize: onResize,
	}
}

// SetResizeHandler registers (or clears) the callback invoked when a
// nodelink.FrameResize frame arrives on the stream.
func (p *nodelinkFramePipe) SetResizeHandler(fn func(rows, cols uint16)) {
	p.resizeMu.Lock()
	p.onResize = fn
	p.resizeMu.Unlock()
}

func (p *nodelinkFramePipe) Read(dst []byte) (int, error) {
	p.readMu.Lock()
	defer p.readMu.Unlock()

	if len(p.readBuf) > 0 {
		n := copy(dst, p.readBuf)
		p.readBuf = p.readBuf[n:]
		return n, nil
	}

	for {
		typ, payload, err := nodelink.ReadFrame(p.conn)
		if err != nil {
			return 0, err
		}
		switch typ {
		case nodelink.FrameStdin:
			if len(payload) == 0 {
				return 0, io.EOF
			}
			n := copy(dst, payload)
			if n < len(payload) {
				p.readBuf = append(p.readBuf[:0], payload[n:]...)
			}
			return n, nil
		case nodelink.FrameResize:
			p.resizeMu.RLock()
			fn := p.onResize
			p.resizeMu.RUnlock()
			if fn != nil {
				if rows, cols, decErr := nodelink.DecodeResizePayload(payload); decErr == nil {
					fn(rows, cols)
				}
			}
		case nodelink.FrameExit, nodelink.FrameError:
			return 0, io.EOF
		}
	}
}

func (p *nodelinkFramePipe) Write(src []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	if len(src) == 0 {
		return 0, nil
	}
	if err := writeChunkedFrames(p.conn, nodelink.FrameStdout, src); err != nil {
		return 0, err
	}
	return len(src), nil
}

func (p *nodelinkFramePipe) writeExit(code int32) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.done {
		return nil
	}
	p.done = true
	return nodelink.WriteExitFrame(p.conn, code)
}

func (p *nodelinkFramePipe) writeError(msg string) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.done {
		return nil
	}
	p.done = true
	return nodelink.WriteErrorFrame(p.conn, msg)
}

func (p *nodelinkFramePipe) Close() error {
	err := p.writeExit(0)
	_ = p.conn.SetReadDeadline(time.Now())
	return err
}

func (a *Agent) handleTunnelStream(ctx context.Context, hdr nodelink.StreamHeader, stream net.Conn) {
	defer stream.Close()

	// Defense-in-depth SSRF validation against active NetworkEndpoints on this node.
	allowedIPs, err := a.authorizeTunnelEndpoints(ctx, hdr.SandboxID)
	if err != nil {
		a.Logger.Warn("nodeagent tunnel endpoint lookup failed",
			slog.String("sandbox_id", hdr.SandboxID),
			slog.String("error", err.Error()),
		)
		return
	}
	if err := nodelink.ValidateTunnelTarget(hdr.SandboxID, hdr.TargetIP, hdr.TargetPort, allowedIPs); err != nil {
		a.Logger.Warn("nodeagent tunnel target rejected",
			slog.String("sandbox_id", hdr.SandboxID),
			slog.String("target_ip", hdr.TargetIP),
			slog.Int("target_port", hdr.TargetPort),
			slog.String("error", err.Error()),
		)
		return
	}

	addr := net.JoinHostPort(hdr.TargetIP, strconv.Itoa(hdr.TargetPort))
	dialer := &net.Dialer{Timeout: tunnelDialTimeout}
	backend, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		a.Logger.Warn("nodeagent tunnel dial failed",
			slog.String("sandbox_id", hdr.SandboxID),
			slog.String("addr", addr),
			slog.String("error", err.Error()),
		)
		return
	}
	defer backend.Close()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = backend.Close()
		_ = stream.Close()
	})
	defer stopCancel()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(backend, stream)
		if tc, ok := backend.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		} else {
			_ = backend.Close()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, backend)
		_ = stream.Close()
	}()
	wg.Wait()
}

func (a *Agent) handleDiskTransferStream(ctx context.Context, hdr nodelink.StreamHeader, stream net.Conn) {
	defer stream.Close()

	if err := cri.ValidateSandboxID(hdr.SandboxID); err != nil {
		_ = writeDiskTransferAck(stream, diskTransferAckError, err.Error())
		return
	}
	sbxDir, err := cri.SandboxDir(a.Config.StateDir, hdr.SandboxID)
	if err != nil {
		_ = writeDiskTransferAck(stream, diskTransferAckError, err.Error())
		return
	}

	if hdr.MigrationID != "" {
		a.localMu.Lock()
		a.activeMigrations[hdr.MigrationID] = struct{}{}
		a.localMu.Unlock()
		defer func() {
			a.localMu.Lock()
			delete(a.activeMigrations, hdr.MigrationID)
			a.localMu.Unlock()
		}()
	}
	if hdr.SandboxID != "" {
		a.localMu.Lock()
		a.activeSandboxMigrations[hdr.SandboxID]++
		a.localMu.Unlock()
		defer func() {
			a.localMu.Lock()
			if a.activeSandboxMigrations[hdr.SandboxID] <= 1 {
				delete(a.activeSandboxMigrations, hdr.SandboxID)
			} else {
				a.activeSandboxMigrations[hdr.SandboxID]--
			}
			a.localMu.Unlock()
		}()
	}

	var modeBuf [1]byte
	if _, err := io.ReadFull(stream, modeBuf[:]); err != nil {
		return
	}

	switch modeBuf[0] {
	case DiskTransferModePush:
		if err := receiveSparseDisk(ctx, stream, sbxDir); err != nil {
			a.Logger.Warn("nodeagent disk transfer receive failed",
				slog.String("sandbox_id", hdr.SandboxID),
				slog.String("migration_id", hdr.MigrationID),
				slog.String("error", err.Error()),
			)
			_ = writeDiskTransferAck(stream, diskTransferAckError, err.Error())
			return
		}
		_ = writeDiskTransferAck(stream, diskTransferAckOK, "")

	case DiskTransferModePull:
		// Quiesce any running local VM/runtime before reading disk bytes so
		// QEMU/Firecracker flush dirty pages and QCOW2 metadata cleanly.
		a.quiesceLocalSandbox(ctx, hdr.SandboxID)
		srcPath := findSandboxDiskPath(sbxDir)
		if srcPath == "" {
			// OCI-backed container sandboxes (e.g. Podman) have no VM disk file;
			// send explicit DiskTransferPullStatusNoDisk so errors are never
			// mistaken for a diskless sandbox.
			_ = writeFull(stream, []byte{DiskTransferPullStatusNoDisk})
			return
		}
		transferPath, cleanup, err := flattenQCOW2IfNeeded(ctx, srcPath)
		if err != nil {
			a.Logger.Warn("nodeagent disk transfer flatten qcow2 failed",
				slog.String("sandbox_id", hdr.SandboxID),
				slog.String("migration_id", hdr.MigrationID),
				slog.String("error", err.Error()),
			)
			_ = writeDiskTransferPullError(stream, err.Error())
			return
		}
		defer cleanup()
		if err := writeFull(stream, []byte{DiskTransferPullStatusData}); err != nil {
			return
		}
		if err := sendSparseDisk(ctx, stream, transferPath); err != nil {
			a.Logger.Warn("nodeagent disk transfer send failed",
				slog.String("sandbox_id", hdr.SandboxID),
				slog.String("migration_id", hdr.MigrationID),
				slog.String("error", err.Error()),
			)
		}

	case DiskTransferModeCleanup:
		if err := a.cleanupLocalSandbox(ctx, hdr.SandboxID); err != nil {
			a.Logger.Warn("nodeagent migration source cleanup failed",
				slog.String("sandbox_id", hdr.SandboxID),
				slog.String("migration_id", hdr.MigrationID),
				slog.String("error", err.Error()),
			)
			_ = writeDiskTransferAck(stream, diskTransferAckError, err.Error())
			return
		}
		_ = writeDiskTransferAck(stream, diskTransferAckOK, "")

	default:
		_ = writeDiskTransferAck(stream, diskTransferAckError, fmt.Sprintf("unknown disk transfer mode %d", modeBuf[0]))
	}
}

func (a *Agent) quiesceLocalSandbox(ctx context.Context, sandboxID string) {
	stopped := false
	a.cacheMu.RLock()
	sbx, ok := a.sandboxes[sandboxID]
	a.cacheMu.RUnlock()
	if ok && sbx.Spec.Runtime != "" {
		if rt, exists := a.CRI.Get(sbx.Spec.Runtime); exists {
			if st, err := rt.Status(ctx, sandboxID); err == nil && st.State != cri.StateStopped {
				if stopErr := rt.Stop(ctx, sandboxID, defaultStopTimeout); stopErr != nil && !errors.Is(stopErr, cri.ErrNotFound) {
					a.Logger.Warn("nodeagent migration quiesce stop failed",
						slog.String("sandbox_id", sandboxID),
						slog.String("runtime", string(sbx.Spec.Runtime)),
						slog.String("error", stopErr.Error()),
					)
				}
				stopped = true
			}
		}
	}
	if !stopped {
		runtimes := a.CRI.List()
		if handle, err := cri.LoadHandle(a.Config.StateDir, sandboxID); err == nil && handle.Runtime != "" {
			if rt, exists := a.CRI.Get(handle.Runtime); exists {
				runtimes = []cri.Runtime{rt}
			} else {
				runtimes = nil
			}
		}
		for _, rt := range runtimes {
			if st, err := rt.Status(ctx, sandboxID); err == nil && st.State != cri.StateStopped {
				if stopErr := rt.Stop(ctx, sandboxID, defaultStopTimeout); stopErr != nil && !errors.Is(stopErr, cri.ErrNotFound) {
					a.Logger.Warn("nodeagent migration quiesce stop failed",
						slog.String("sandbox_id", sandboxID),
						slog.String("error", stopErr.Error()),
					)
				}
			}
		}
	}
}

// flattenQCOW2IfNeeded converts a thin QCOW2 overlay (which references a node-local
// backing file) into a standalone QCOW2 image before streaming it to a peer node.
func flattenQCOW2IfNeeded(ctx context.Context, srcPath string) (string, func(), error) {
	noop := func() {}
	if !strings.HasSuffix(strings.ToLower(srcPath), ".qcow2") {
		return srcPath, noop, nil
	}
	qemuImg, err := exec.LookPath("qemu-img")
	if err != nil {
		return srcPath, noop, nil
	}
	outPath := srcPath + ".standalone.migrating"
	_ = os.Remove(outPath)
	cmd := exec.CommandContext(ctx, qemuImg, "convert", "-f", "qcow2", "-O", "qcow2", srcPath, outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(outPath)
		return "", noop, fmt.Errorf("qemu-img convert %s: %w: %s", srcPath, err, strings.TrimSpace(string(out)))
	}
	cleanup := func() {
		_ = os.Remove(outPath)
	}
	return outPath, cleanup, nil
}

// PushSparseDisk streams srcPath over a StreamDiskTransfer connection using sparse
// SHA-256-verified chunks and waits for the receiver's atomic-rename ACK.
func PushSparseDisk(ctx context.Context, stream io.ReadWriter, srcPath string) error {
	if _, err := stream.Write([]byte{DiskTransferModePush}); err != nil {
		return err
	}
	if err := sendSparseDisk(ctx, stream, srcPath); err != nil {
		return err
	}
	return readDiskTransferAck(stream)
}

func sendSparseDisk(ctx context.Context, w io.Writer, srcPath string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open source disk %s: %w", srcPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat source disk: %w", err)
	}
	totalSize := uint64(info.Size())

	// Compute full-file SHA-256 for end-to-end verification.
	fullHasher := sha256.New()
	if _, err := io.Copy(fullHasher, f); err != nil {
		return fmt.Errorf("hash source disk: %w", err)
	}
	var expectedFull [32]byte
	copy(expectedFull[:], fullHasher.Sum(nil))

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	// Preamble: 8-byte totalSize + 32-byte expectedFullSHA256.
	var preamble [40]byte
	binary.BigEndian.PutUint64(preamble[0:8], totalSize)
	copy(preamble[8:40], expectedFull[:])
	if err := writeFull(w, preamble[:]); err != nil {
		return err
	}

	buf := make([]byte, defaultDiskChunkSize)
	var offset uint64
	for offset < totalSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if !allZeroBytes(chunk) {
				sum := sha256.Sum256(chunk)
				var hdr [44]byte // 8-byte offset + 4-byte length + 32-byte sha256
				binary.BigEndian.PutUint64(hdr[0:8], offset)
				binary.BigEndian.PutUint32(hdr[8:12], uint32(n))
				copy(hdr[12:44], sum[:])
				if err := writeFull(w, hdr[:]); err != nil {
					return err
				}
				if err := writeFull(w, chunk); err != nil {
					return err
				}
			}
			offset += uint64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return readErr
		}
	}

	// Terminal EOF sentinel: offset=0, length=0.
	var eofHdr [12]byte
	return writeFull(w, eofHdr[:])
}

func receiveSparseDisk(ctx context.Context, r io.Reader, sbxDir string) error {
	if err := os.MkdirAll(sbxDir, 0o750); err != nil {
		return fmt.Errorf("create sandbox dir %s: %w", sbxDir, err)
	}

	var preamble [40]byte
	if _, err := io.ReadFull(r, preamble[:]); err != nil {
		return fmt.Errorf("read disk transfer preamble: %w", err)
	}
	totalSize := binary.BigEndian.Uint64(preamble[0:8])
	if totalSize > math.MaxInt64 {
		return fmt.Errorf("disk transfer total size %d exceeds max int64", totalSize)
	}
	expectedFull := preamble[8:40]

	migratingPath := filepath.Join(sbxDir, "rootfs.migrating")
	finalPath := filepath.Join(sbxDir, "rootfs.ext4")

	f, err := os.OpenFile(migratingPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("create migrating rootfs %s: %w", migratingPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(migratingPath)
		}
	}()

	if err := f.Truncate(int64(totalSize)); err != nil {
		return fmt.Errorf("truncate migrating rootfs: %w", err)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var chunkHdr [12]byte
		if _, err := io.ReadFull(r, chunkHdr[:]); err != nil {
			return fmt.Errorf("read chunk header: %w", err)
		}
		offset := binary.BigEndian.Uint64(chunkHdr[0:8])
		length := binary.BigEndian.Uint32(chunkHdr[8:12])
		if length == 0 {
			break
		}
		if length > maxDiskTransferChunkSize {
			return fmt.Errorf("chunk length %d exceeds max %d", length, maxDiskTransferChunkSize)
		}
		if offset > totalSize || uint64(length) > totalSize-offset {
			return fmt.Errorf("chunk range [%d, %d) exceeds total disk size %d", offset, offset+uint64(length), totalSize)
		}

		var wantHash [32]byte
		if _, err := io.ReadFull(r, wantHash[:]); err != nil {
			return fmt.Errorf("read chunk sha256: %w", err)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return fmt.Errorf("read chunk payload: %w", err)
		}

		gotHash := sha256.Sum256(payload)
		if !bytes.Equal(gotHash[:], wantHash[:]) {
			return fmt.Errorf("chunk at offset %d failed sha256 verification", offset)
		}

		if _, err := f.WriteAt(payload, int64(offset)); err != nil {
			return fmt.Errorf("write chunk at offset %d: %w", offset, err)
		}
	}

	// Verify full-file SHA-256 if caller provided a non-zero digest.
	if !allZeroBytes(expectedFull) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		fullHasher := sha256.New()
		if _, err := io.Copy(fullHasher, f); err != nil {
			return fmt.Errorf("verify full disk sha256: %w", err)
		}
		if !bytes.Equal(fullHasher.Sum(nil), expectedFull) {
			return errors.New("full disk sha256 mismatch")
		}
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync migrating rootfs: %w", err)
	}

	// Detect QCOW2 magic ("QFI\xfb") so QEMU disks land at disk.qcow2 while
	// Firecracker ext4 disks land at rootfs.ext4.
	var magic [4]byte
	if _, err := f.ReadAt(magic[:], 0); err == nil && magic == [4]byte{'Q', 'F', 'I', 0xfb} {
		finalPath = filepath.Join(sbxDir, "disk.qcow2")
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("close migrating rootfs: %w", err)
	}

	if err := os.Rename(migratingPath, finalPath); err != nil {
		return fmt.Errorf("atomic rename migrating rootfs: %w", err)
	}
	cleanup = false
	return nil
}

// findSandboxDiskPath returns the primary VM disk file in sbxDir, supporting
// both Firecracker (rootfs.ext4) and QEMU (disk.qcow2).
func findSandboxDiskPath(sbxDir string) string {
	for _, name := range []string{"rootfs.ext4", "disk.qcow2"} {
		cand := filepath.Join(sbxDir, name)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Size() > 0 {
			return cand
		}
	}
	return ""
}

func writeDiskTransferPullError(w io.Writer, msg string) error {
	var hdr [5]byte
	hdr[0] = DiskTransferPullStatusError
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(msg)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	if len(msg) > 0 {
		return writeFull(w, []byte(msg))
	}
	return nil
}

// ReadDiskTransferPullStatus reads the 1-byte status prefix of a DiskTransferModePull response.
// Returns DiskTransferPullStatusData, DiskTransferPullStatusNoDisk, or an error.
func ReadDiskTransferPullStatus(r io.Reader) (byte, error) {
	var status [1]byte
	if _, err := io.ReadFull(r, status[:]); err != nil {
		return 0, fmt.Errorf("read disk transfer pull status: %w", err)
	}
	switch status[0] {
	case DiskTransferPullStatusData, DiskTransferPullStatusNoDisk:
		return status[0], nil
	case DiskTransferPullStatusError:
		var lenBuf [4]byte
		if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
			return DiskTransferPullStatusError, fmt.Errorf("disk transfer pull failed (truncated error): %w", err)
		}
		msgLen := binary.BigEndian.Uint32(lenBuf[:])
		if msgLen > 0 && msgLen <= 64*1024 {
			buf := make([]byte, msgLen)
			if _, err := io.ReadFull(r, buf); err != nil {
				return DiskTransferPullStatusError, err
			}
			return DiskTransferPullStatusError, fmt.Errorf("disk transfer pull failed: %s", string(buf))
		}
		return DiskTransferPullStatusError, errors.New("disk transfer pull failed")
	default:
		return status[0], fmt.Errorf("unknown disk transfer pull status %d", status[0])
	}
}

func writeDiskTransferAck(w io.Writer, status byte, msg string) error {
	var hdr [5]byte
	hdr[0] = status
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(msg)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	if len(msg) > 0 {
		return writeFull(w, []byte(msg))
	}
	return nil
}

// ReadDiskTransferAck reads the receiver's disk transfer ACK frame.
func ReadDiskTransferAck(r io.Reader) error {
	return readDiskTransferAck(r)
}

func readDiskTransferAck(r io.Reader) error {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return fmt.Errorf("read disk transfer ack: %w", err)
	}
	msgLen := binary.BigEndian.Uint32(hdr[1:5])
	var msg string
	if msgLen > 0 && msgLen <= 64*1024 {
		buf := make([]byte, msgLen)
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		msg = string(buf)
	}
	if hdr[0] != diskTransferAckOK {
		return fmt.Errorf("disk transfer rejected: %s", msg)
	}
	return nil
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func allZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}
