package nodeagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/firecracker"
	"github.com/Rashid2G/compute/internal/cri/podman"
	"github.com/Rashid2G/compute/internal/cri/qemu"
	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

type countingExecRuntime struct {
	*mockRuntime
	execMu    sync.Mutex
	execCalls int
	lastCmd   []string
}

func (c *countingExecRuntime) Exec(ctx context.Context, sandboxID string, req cri.ExecSpec) (*cri.ExecResult, error) {
	c.execMu.Lock()
	c.execCalls++
	c.lastCmd = append([]string(nil), req.Cmd...)
	c.execMu.Unlock()
	return c.mockRuntime.Exec(ctx, sandboxID, req)
}

func TestStartupScriptRunsOnceAcrossReconciles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_startup_1"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	rt := &countingExecRuntime{mockRuntime: newMockRuntime(model.RuntimeFirecracker)}
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	stateDir := t.TempDir()
	agent := New(Config{
		NodeID:        nodeID,
		StateDir:      stateDir,
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	agent.CRI = criReg
	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_startup_1", Name: "startup-test", TenantID: "ten_1"},
		Spec: model.SandboxSpec{
			Runtime:       model.RuntimeFirecracker,
			DesiredState:  model.DesiredStateRunning,
			StartupScript: "echo hello > /tmp/booted",
		},
		Binding: &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	waitUntil(t, 5*time.Second, "sandbox running and startup_script executed", func() bool {
		var cur model.Sandbox
		if st.Get(ctx, model.KindSandbox, sbx.ID, &cur) != nil {
			return false
		}
		agent.cacheMu.RLock()
		cached, ok := agent.sandboxes[sbx.ID]
		agent.cacheMu.RUnlock()
		return cur.Status.Phase == "Running" && ok && cached.Status.Phase == "Running"
	})

	rt.execMu.Lock()
	firstExecCalls := rt.execCalls
	gotCmd := append([]string(nil), rt.lastCmd...)
	rt.execMu.Unlock()
	if firstExecCalls != 1 {
		t.Fatalf("expected startup_script Exec to run once, got %d", firstExecCalls)
	}
	if len(gotCmd) != 3 || gotCmd[0] != "/bin/sh" || gotCmd[1] != "-c" || gotCmd[2] != "echo hello > /tmp/booted" {
		t.Fatalf("unexpected startup_script cmd: %v", gotCmd)
	}

	// Re-reconcile directly and verify startup_script does NOT run a second time.
	if err := agent.reconcileSandbox(ctx, sbx.ID); err != nil {
		t.Fatalf("second reconcileSandbox: %v", err)
	}
	rt.execMu.Lock()
	secondExecCalls := rt.execCalls
	rt.execMu.Unlock()
	if secondExecCalls != 1 {
		t.Fatalf("expected startup_script Exec count to remain 1, got %d", secondExecCalls)
	}

	// Verify marker file was persisted on disk.
	marker := filepath.Join(stateDir, "sandboxes", sbx.ID, "startup_script.done")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected startup_script.done marker at %s: %v", marker, err)
	}
}

func TestNodelinkFramePipeResizeHandler(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	pipe := newNodelinkFramePipe(c2, nil)
	var mu sync.Mutex
	var gotRows, gotCols uint16
	resized := make(chan struct{}, 1)
	pipe.SetResizeHandler(func(rows, cols uint16) {
		mu.Lock()
		gotRows, gotCols = rows, cols
		mu.Unlock()
		select {
		case resized <- struct{}{}:
		default:
		}
	})

	go func() {
		_ = nodelink.WriteResizeFrame(c1, 40, 120)
		_ = nodelink.WriteFrame(c1, nodelink.FrameStdin, []byte("ok"))
		_ = nodelink.WriteExitFrame(c1, 0)
	}()

	buf := make([]byte, 16)
	n, err := pipe.Read(buf)
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("pipe.Read = (%q, %v), want (\"ok\", nil)", string(buf[:n]), err)
	}
	select {
	case <-resized:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for resize callback")
	}
	mu.Lock()
	if gotRows != 40 || gotCols != 120 {
		mu.Unlock()
		t.Fatalf("resize = (%d, %d), want (40, 120)", gotRows, gotCols)
	}
	mu.Unlock()
}

func TestDiskTransferQCOW2PullAndPush(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	qcowData := append([]byte{'Q', 'F', 'I', 0xfb}, bytes.Repeat([]byte{0x42}, 4096)...)
	srcPath := filepath.Join(srcDir, "disk.qcow2")
	if err := os.WriteFile(srcPath, qcowData, 0o640); err != nil {
		t.Fatalf("WriteFile src qcow2: %v", err)
	}

	if got := findSandboxDiskPath(srcDir); got != srcPath {
		t.Fatalf("findSandboxDiskPath = %q, want %q", got, srcPath)
	}

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- sendSparseDisk(ctx, pw, srcPath)
		_ = pw.Close()
	}()

	if err := receiveSparseDisk(ctx, pr, dstDir); err != nil {
		t.Fatalf("receiveSparseDisk: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("sendSparseDisk: %v", err)
	}

	dstPath := filepath.Join(dstDir, "disk.qcow2")
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("ReadFile dst disk.qcow2: %v", err)
	}
	if !bytes.Equal(got, qcowData) {
		t.Fatalf("transferred disk.qcow2 content mismatch: got %d bytes, want %d bytes", len(got), len(qcowData))
	}
}

func TestMigratedSandboxCleansUpLocalRuntime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const srcNode = "nod_src_1"
	const dstNode = "nod_dst_2"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, srcNode, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	rt := newMockRuntime(model.RuntimeFirecracker)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	agent := New(Config{
		NodeID:        srcNode,
		StateDir:      t.TempDir(),
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	agent.CRI = criReg
	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(srcNode)
	})

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_mig_cleanup", Name: "mig-cleanup", TenantID: "ten_1"},
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimeFirecracker,
			DesiredState: model.DesiredStateRunning,
		},
		Binding: &model.SandboxBinding{NodeID: srcNode, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	waitUntil(t, 5*time.Second, "sandbox running on srcNode", func() bool {
		st, err := rt.Status(ctx, sbx.ID)
		return err == nil && st.State == cri.StateRunning
	})

	// Wait until the agent has also reported Running status to the store before
	// simulating migration switchover, and retry OCC conflicts if another status
	// update lands concurrently.
	waitUntil(t, 5*time.Second, "sandbox Running in store", func() bool {
		var s model.Sandbox
		return st.Get(ctx, model.KindSandbox, sbx.ID, &s) == nil && s.Status.Phase == "Running"
	})

	// Simulate migration switchover: Binding.NodeID moves to dstNode.
	var bindErr error
	for range 5 {
		var cur model.Sandbox
		if err := st.Get(ctx, model.KindSandbox, sbx.ID, &cur); err != nil {
			t.Fatalf("get sandbox: %v", err)
		}
		_, bindErr = st.UpdateBinding(ctx, model.KindSandbox, sbx.ID, cur.ResourceVersion, &model.SandboxBinding{
			NodeID:  dstNode,
			BoundAt: time.Now().UTC(),
			Epoch:   2,
		})
		if bindErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if bindErr != nil {
		t.Fatalf("UpdateBinding: %v", bindErr)
	}

	// Source node should automatically receive synthetic DELETED and tear down local VM!
	waitUntil(t, 5*time.Second, "local runtime cleaned up on srcNode", func() bool {
		_, err := rt.Status(ctx, sbx.ID)
		return err != nil
	})
}

func TestRestartPolicyAlwaysRecoversKilledRuntime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_liveness_1"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	rt := newMockRuntime(model.RuntimePodman)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	agent := New(Config{
		NodeID:              nodeID,
		StateDir:            t.TempDir(),
		PipeConn:            nodeConn,
		LeaseInterval:       time.Second,
		HealthCheckInterval: 50 * time.Millisecond,
	})
	agent.CRI = criReg
	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_liveness_1", Name: "liveness-test", TenantID: "ten_1"},
		Spec: model.SandboxSpec{
			Runtime:       model.RuntimePodman,
			DesiredState:  model.DesiredStateRunning,
			RestartPolicy: "Always",
		},
		Binding: &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	waitUntil(t, 5*time.Second, "sandbox initially running", func() bool {
		st, err := rt.Status(ctx, sbx.ID)
		return err == nil && st.State == cri.StateRunning
	})

	// Simulate out-of-band kill (e.g., podman kill) without any store/watch event.
	if err := rt.Stop(ctx, sbx.ID, time.Second); err != nil {
		t.Fatalf("simulate out-of-band stop: %v", err)
	}
	if st, err := rt.Status(ctx, sbx.ID); err != nil || st.State != cri.StateStopped {
		t.Fatalf("expected stopped after kill, got st=%+v err=%v", st, err)
	}

	// Liveness loop should detect the stopped runtime and restart it back to StateRunning.
	waitUntil(t, 5*time.Second, "sandbox restarted to StateRunning", func() bool {
		st, err := rt.Status(ctx, sbx.ID)
		return err == nil && st.State == cri.StateRunning
	})
}

func TestDiskTransferPullQuiescesRunningRuntime(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	rt := newMockRuntime(model.RuntimeQEMU)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	agent := New(Config{
		NodeID:   "nod_pull_quiesce",
		StateDir: stateDir,
	})
	agent.CRI = criReg

	const sbxID = "sbx_pull_quiesce"
	if _, err := rt.Create(ctx, cri.SandboxConfig{ID: sbxID}); err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	if err := rt.Start(ctx, sbxID); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	if st, err := rt.Status(ctx, sbxID); err != nil || st.State != cri.StateRunning {
		t.Fatalf("expected running before pull, got st=%+v err=%v", st, err)
	}

	sbxDir := filepath.Join(stateDir, "sandboxes", sbxID)
	if err := os.MkdirAll(sbxDir, 0o750); err != nil {
		t.Fatalf("mkdir sbxDir: %v", err)
	}
	diskData := bytes.Repeat([]byte{0x42}, 4096)
	if err := os.WriteFile(filepath.Join(sbxDir, "rootfs.ext4"), diskData, 0o640); err != nil {
		t.Fatalf("write rootfs.ext4: %v", err)
	}

	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.handleDiskTransferStream(ctx, nodelink.StreamHeader{
			Type:        nodelink.StreamDiskTransfer,
			SandboxID:   sbxID,
			MigrationID: "mig_quiesce_1",
		}, serverConn)
	}()

	if _, err := clientConn.Write([]byte{DiskTransferModePull}); err != nil {
		t.Fatalf("write pull mode: %v", err)
	}
	pullStatus, err := ReadDiskTransferPullStatus(clientConn)
	if err != nil {
		t.Fatalf("read pull status: %v", err)
	}
	if pullStatus != DiskTransferPullStatusData {
		t.Fatalf("pullStatus = %d, want %d", pullStatus, DiskTransferPullStatusData)
	}
	streamed, err := io.ReadAll(clientConn)
	_ = clientConn.Close()
	<-done
	if err != nil {
		t.Fatalf("read pulled disk stream: %v", err)
	}
	if len(streamed) == 0 {
		t.Fatal("expected non-empty sparse disk stream")
	}

	// Runtime must have been quiesced (stopped) before/during pull.
	st, err := rt.Status(ctx, sbxID)
	if err != nil {
		t.Fatalf("status after pull: %v", err)
	}
	if st.State != cri.StateStopped {
		t.Fatalf("expected runtime to be stopped after DiskTransferModePull, got %q", st.State)
	}
}

func TestDiskTransferCleanupSynchronouslyTearsDownRuntime(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	rt := newMockRuntime(model.RuntimeFirecracker)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	agent := New(Config{
		NodeID:   "nod_cleanup_sync",
		StateDir: stateDir,
	})
	agent.CRI = criReg

	const sbxID = "sbx_cleanup_sync"
	if _, err := rt.Create(ctx, cri.SandboxConfig{ID: sbxID}); err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	if err := rt.Start(ctx, sbxID); err != nil {
		t.Fatalf("start runtime: %v", err)
	}

	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		agent.handleDiskTransferStream(ctx, nodelink.StreamHeader{
			Type:        nodelink.StreamDiskTransfer,
			SandboxID:   sbxID,
			MigrationID: "mig_cleanup_1",
		}, serverConn)
	}()

	if _, err := clientConn.Write([]byte{DiskTransferModeCleanup}); err != nil {
		t.Fatalf("write cleanup mode: %v", err)
	}
	if err := ReadDiskTransferAck(clientConn); err != nil {
		t.Fatalf("expected OK ack from DiskTransferModeCleanup, got: %v", err)
	}
	_ = clientConn.Close()
	<-done

	// Immediately upon receiving OK ACK, the local runtime must already be deleted.
	if st, err := rt.Status(ctx, sbxID); err == nil {
		t.Fatalf("expected runtime to be deleted before cleanup ACK, still got %+v", st)
	}
}

type recordingPodmanRunner struct {
	mu   sync.Mutex
	cmds [][]string
}

func (r *recordingPodmanRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) (podman.CommandResult, error) {
	r.mu.Lock()
	r.cmds = append(r.cmds, append([]string(nil), args...))
	r.mu.Unlock()
	return podman.CommandResult{ExitCode: 0}, nil
}

func TestRuntimeHandleIsolationAndCleanupDispatch(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	const podmanID = "sbx_podman_iso"
	const fcID = "sbx_fc_iso"

	if err := cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID:   podmanID,
		Runtime:     model.RuntimePodman,
		ContainerID: podman.ContainerName(podmanID),
		StateDir:    stateDir,
		State:       string(cri.StateRunning),
	}); err != nil {
		t.Fatalf("save podman handle: %v", err)
	}
	if err := cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID: fcID,
		Runtime:   model.RuntimeFirecracker,
		StateDir:  stateDir,
		State:     string(cri.StateRunning),
	}); err != nil {
		t.Fatalf("save firecracker handle: %v", err)
	}

	runner := &recordingPodmanRunner{}
	fcDrv := firecracker.NewDriver(firecracker.Config{StateDir: stateDir})
	qemuDrv := qemu.NewDriver(qemu.Config{StateDir: stateDir})
	podDrv := podman.NewDriver(podman.Config{StateDir: stateDir, Runner: runner})

	// Firecracker and QEMU must NOT claim a Podman handle.json.
	if _, err := fcDrv.Status(ctx, podmanID); !errors.Is(err, cri.ErrNotFound) {
		t.Fatalf("firecracker.Status(podmanID) = %v, want cri.ErrNotFound", err)
	}
	if _, err := qemuDrv.Status(ctx, podmanID); !errors.Is(err, cri.ErrNotFound) {
		t.Fatalf("qemu.Status(podmanID) = %v, want cri.ErrNotFound", err)
	}
	// Podman must NOT claim a Firecracker handle.json.
	if _, err := podDrv.Status(ctx, fcID); !errors.Is(err, cri.ErrNotFound) {
		t.Fatalf("podman.Status(fcID) = %v, want cri.ErrNotFound", err)
	}

	// Register all 3 drivers and verify cleanupLocalSandbox dispatches strictly to Podman.
	criReg := cri.NewRegistry()
	_ = criReg.Register(fcDrv)
	_ = criReg.Register(podDrv)
	_ = criReg.Register(qemuDrv)

	agent := New(Config{
		NodeID:   "nod_iso_1",
		StateDir: stateDir,
	})
	agent.CRI = criReg

	if err := agent.cleanupLocalSandbox(ctx, podmanID); err != nil {
		t.Fatalf("cleanupLocalSandbox(podmanID): %v", err)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	foundRm := false
	for _, args := range runner.cmds {
		if strings.Join(args, " ") == "rm -f "+podman.ContainerName(podmanID) {
			foundRm = true
			break
		}
	}
	if !foundRm {
		t.Fatalf("expected podman rm -f %s to be executed, got cmds: %v", podman.ContainerName(podmanID), runner.cmds)
	}
}

func TestFlattenQCOW2IfNeeded(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Create a stub qemu-img in a temp bin dir and prepend to PATH.
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	stubPath := filepath.Join(binDir, "qemu-img")
	stubScript := "#!/bin/sh\n" +
		"if [ \"$1\" != \"convert\" ] || [ \"$2\" != \"-f\" ] || [ \"$3\" != \"qcow2\" ] || [ \"$4\" != \"-O\" ] || [ \"$5\" != \"qcow2\" ]; then\n" +
		"  echo \"unexpected args: $@\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"printf 'STANDALONE_QCOW2:' > \"$7\"\n" +
		"cat \"$6\" >> \"$7\"\n"
	if err := os.WriteFile(stubPath, []byte(stubScript), 0o755); err != nil {
		t.Fatalf("write stub qemu-img: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 1. QCOW2 file is flattened to <src>.standalone.migrating and cleaned up on cleanup().
	srcQCOW2 := filepath.Join(tmpDir, "disk.qcow2")
	if err := os.WriteFile(srcQCOW2, []byte("thin-overlay"), 0o640); err != nil {
		t.Fatalf("write src qcow2: %v", err)
	}
	flatPath, cleanup, err := flattenQCOW2IfNeeded(ctx, srcQCOW2)
	if err != nil {
		t.Fatalf("flattenQCOW2IfNeeded(qcow2): %v", err)
	}
	wantFlatPath := srcQCOW2 + ".standalone.migrating"
	if flatPath != wantFlatPath {
		t.Fatalf("flatPath = %q, want %q", flatPath, wantFlatPath)
	}
	gotData, err := os.ReadFile(flatPath)
	if err != nil {
		t.Fatalf("read flattened file: %v", err)
	}
	if string(gotData) != "STANDALONE_QCOW2:thin-overlay" {
		t.Fatalf("flattened content = %q, want %q", string(gotData), "STANDALONE_QCOW2:thin-overlay")
	}
	cleanup()
	if _, err := os.Stat(flatPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cleanup to remove %s, stat err = %v", flatPath, err)
	}

	// 2. Non-QCOW2 file is returned as-is without invoking qemu-img.
	srcExt4 := filepath.Join(tmpDir, "rootfs.ext4")
	if err := os.WriteFile(srcExt4, []byte("raw-ext4"), 0o640); err != nil {
		t.Fatalf("write src ext4: %v", err)
	}
	gotPath, cleanupExt4, err := flattenQCOW2IfNeeded(ctx, srcExt4)
	if err != nil {
		t.Fatalf("flattenQCOW2IfNeeded(ext4): %v", err)
	}
	defer cleanupExt4()
	if gotPath != srcExt4 {
		t.Fatalf("gotPath = %q, want %q", gotPath, srcExt4)
	}
}

func TestVolumeLifecycle_PhaseAlignmentDeleteOrderAndSnapshotRestore(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_vol_lifecycle"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	stateDir := t.TempDir()
	ext4Drv, err := csi.NewLocalExt4Driver(stateDir,
		csi.WithFormatter(func(_ context.Context, _ string) error { return nil }),
		csi.WithResizer(func(_ context.Context, _ string) error { return nil }),
	)
	if err != nil {
		t.Fatalf("NewLocalExt4Driver: %v", err)
	}
	volMgr := csi.NewVolumeManager()
	_ = volMgr.RegisterDriver(ext4Drv)
	_ = volMgr.RegisterStorageClass("local-ext4", ext4Drv.Name())

	ag := New(Config{
		NodeID:        nodeID,
		StateDir:      stateDir,
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	ag.Volumes = volMgr
	go func() { _ = ag.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	// 1. Create volume with Phase="Available" (as owned by volume.Controller).
	vol := model.Volume{
		ObjectMeta: model.ObjectMeta{
			ID:         "vol_life_1",
			Name:       "life-1",
			TenantID:   "ten_1",
			Finalizers: []string{model.FinalizerStorageCleanup},
		},
		Spec:    model.VolumeSpec{SizeMB: 4, StorageClass: "local-ext4"},
		Binding: &model.VolumeBinding{NodeID: nodeID, Driver: "local-ext4"},
		Status:  model.VolumeStatus{Phase: "Available"},
	}
	if err := st.Create(ctx, model.KindVolume, &vol); err != nil {
		t.Fatalf("create volume: %v", err)
	}

	waitUntil(t, 5*time.Second, "volume provisioned on disk", func() bool {
		var cur model.Volume
		if st.Get(ctx, model.KindVolume, vol.ID, &cur) != nil {
			return false
		}
		_, statErr := os.Stat(ext4Drv.Path(vol.ID))
		return statErr == nil && cur.Status.ActualSizeMB == 4
	})

	// Verify nodeagent did NOT overwrite Phase="Available" with "Bound".
	var gotVol model.Volume
	if err := st.Get(ctx, model.KindVolume, vol.ID, &gotVol); err != nil {
		t.Fatalf("get volume: %v", err)
	}
	if gotVol.Status.Phase != "Available" {
		t.Fatalf("volume Phase = %q, want Available (must not overwrite with Bound)", gotVol.Status.Phase)
	}

	// 2. Snapshot volume and restore a new volume via SourceSnapshotID.
	if _, err := ext4Drv.Snapshot(ctx, vol.ID, "vsn_src_1"); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	restoredVol := model.Volume{
		ObjectMeta: model.ObjectMeta{
			ID:         "vol_restored_1",
			Name:       "restored-1",
			TenantID:   "ten_1",
			Finalizers: []string{model.FinalizerStorageCleanup},
		},
		Spec: model.VolumeSpec{
			SizeMB:           8,
			StorageClass:     "local-ext4",
			SourceSnapshotID: "vsn_src_1",
		},
		Binding: &model.VolumeBinding{NodeID: nodeID, Driver: "local-ext4"},
		Status:  model.VolumeStatus{Phase: "Available"},
	}
	if err := st.Create(ctx, model.KindVolume, &restoredVol); err != nil {
		t.Fatalf("create restored volume: %v", err)
	}
	waitUntil(t, 5*time.Second, "restored volume provisioned and resized", func() bool {
		info, statErr := os.Stat(ext4Drv.Path(restoredVol.ID))
		return statErr == nil && info.Size() == 8*1024*1024
	})

	// 3. Delete volume: .ext4 must be deleted BEFORE FinalizerStorageCleanup is removed.
	if _, err := st.Delete(ctx, model.KindVolume, vol.ID); err != nil {
		t.Fatalf("delete volume: %v", err)
	}
	waitUntil(t, 5*time.Second, "volume hard-deleted after storage cleanup", func() bool {
		var cur model.Volume
		return errors.Is(st.Get(ctx, model.KindVolume, vol.ID, &cur), store.ErrNotFound)
	})
	if _, statErr := os.Stat(ext4Drv.Path(vol.ID)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected .ext4 file to be removed before finalizer release, stat err = %v", statErr)
	}
}

func TestGuestVolumeMountAndDynamicAttachment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_guest_mnt"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	stateDir := t.TempDir()
	ext4Drv, err := csi.NewLocalExt4Driver(stateDir,
		csi.WithFormatter(func(_ context.Context, _ string) error { return nil }),
		csi.WithResizer(func(_ context.Context, _ string) error { return nil }),
	)
	if err != nil {
		t.Fatalf("NewLocalExt4Driver: %v", err)
	}
	volMgr := csi.NewVolumeManager()
	_ = volMgr.RegisterDriver(ext4Drv)
	_ = volMgr.RegisterStorageClass("local-ext4", ext4Drv.Name())

	rt := newMockRuntime(model.RuntimeFirecracker)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	var mountMu sync.Mutex
	var mounted []string
	ag := New(Config{
		NodeID:        nodeID,
		StateDir:      stateDir,
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
		GuestVolumeMounter: func(_ context.Context, _ model.Sandbox, device, mountPath, _ string, _ bool) error {
			mountMu.Lock()
			mounted = append(mounted, device+"->"+mountPath)
			mountMu.Unlock()
			return nil
		},
	})
	ag.CRI = criReg
	ag.Volumes = volMgr
	go func() { _ = ag.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	vol := model.Volume{
		ObjectMeta: model.ObjectMeta{ID: "vol_gm_1", Name: "gm-1", TenantID: "ten_1"},
		Spec:       model.VolumeSpec{SizeMB: 4, StorageClass: "local-ext4"},
		Binding:    &model.VolumeBinding{NodeID: nodeID, Driver: "local-ext4"},
	}
	if err := st.Create(ctx, model.KindVolume, &vol); err != nil {
		t.Fatalf("create volume: %v", err)
	}
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_gm_1", Name: "gm-sbx", TenantID: "ten_1"},
		Spec: model.SandboxSpec{
			Runtime:      model.RuntimeFirecracker,
			DesiredState: model.DesiredStateRunning,
			Volumes:      []model.SandboxVolumeRef{{VolumeID: vol.ID, MountPath: "/data"}},
		},
		Binding: &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	att := model.VolumeAttachment{
		ObjectMeta: model.ObjectMeta{ID: "vat_gm_1", Name: "att-1", TenantID: "ten_1"},
		Spec: model.VolumeAttachmentSpec{
			VolumeID:  vol.ID,
			SandboxID: sbx.ID,
			NodeID:    nodeID,
			MountPath: "/data",
		},
	}
	if err := st.Create(ctx, model.KindVolumeAttachment, &att); err != nil {
		t.Fatalf("create attachment: %v", err)
	}

	waitUntil(t, 5*time.Second, "guest volume mounted and attachment marked Attached", func() bool {
		var cur model.VolumeAttachment
		if st.Get(ctx, model.KindVolumeAttachment, att.ID, &cur) != nil {
			return false
		}
		mountMu.Lock()
		hasMount := len(mounted) > 0
		mountMu.Unlock()
		return cur.Status.Attached && hasMount
	})

	mountMu.Lock()
	if mounted[0] != "/dev/vdb->/data" {
		mountMu.Unlock()
		t.Fatalf("mounted = %v, want [/dev/vdb->/data]", mounted)
	}
	mountMu.Unlock()
}

func TestArtifactPullURLTokenIsolationAndSSRF(t *testing.T) {
	ctx := context.Background()

	// 1. Verify DeriveArtifactBaseURL converts ws(s) -> http(s).
	if got := DeriveArtifactBaseURL("wss://cp.example.com:8443/api/v1/nodelink"); got != "https://cp.example.com:8443" {
		t.Fatalf("DeriveArtifactBaseURL = %q, want https://cp.example.com:8443", got)
	}

	// 2. Verify control-plane pull hits /api/v1/artifacts/blobs/chunks/{hash} WITH Bearer token.
	chunkData := []byte("hello-chunk-data")
	sum := sha256.Sum256(chunkData)
	chunkHash := hex.EncodeToString(sum[:])

	var gotPath, gotAuth string
	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write(chunkData)
	}))
	defer cpSrv.Close()

	ag := New(Config{
		NodeID:          "nod_art_pull",
		StateDir:        t.TempDir(),
		ControlPlaneURL: "ws" + strings.TrimPrefix(cpSrv.URL, "http") + "/api/v1/nodelink",
		Token:           "secret-node-token",
	})
	rc, err := ag.chunkFetcher().FetchChunk(ctx, model.Artifact{ObjectMeta: model.ObjectMeta{ID: "art_1"}}, chunkHash)
	if err != nil {
		t.Fatalf("FetchChunk from control plane: %v", err)
	}
	body, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(body, chunkData) {
		t.Fatalf("chunk body mismatch")
	}
	wantPath := "/api/v1/artifacts/blobs/chunks/" + chunkHash
	if gotPath != wantPath {
		t.Fatalf("chunk pull path = %q, want %q", gotPath, wantPath)
	}
	if gotAuth != "Bearer secret-node-token" {
		t.Fatalf("expected Bearer token on control plane pull, got %q", gotAuth)
	}

	// 3. Verify external SourceURL is rejected by SSRF guard for loopback/private/metadata IPs
	// and never receives Authorization header.
	agExt := New(Config{
		NodeID:   "nod_art_ssrf",
		StateDir: t.TempDir(),
		Token:    "secret-node-token",
	})
	for _, badURL := range []string{
		"http://127.0.0.1:9999/evil",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"file:///etc/passwd",
	} {
		_, err := agExt.chunkFetcher().FetchChunk(ctx, model.Artifact{
			ObjectMeta: model.ObjectMeta{ID: "art_bad"},
			Spec:       model.ArtifactSpec{SourceURL: badURL},
		}, chunkHash)
		if err == nil {
			t.Fatalf("expected SSRF guard to reject %q, got nil error", badURL)
		}
	}
}

func TestSyncSnapshotTearsDownOrphanSandboxes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_orphan_1"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	rt := newMockRuntime(model.RuntimeFirecracker)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	// Pre-create an orphan sandbox locally that does NOT exist in the store.
	if _, err := rt.Create(ctx, cri.SandboxConfig{ID: "sbx_orphan_boot"}); err != nil {
		t.Fatalf("create orphan: %v", err)
	}
	if err := rt.Start(ctx, "sbx_orphan_boot"); err != nil {
		t.Fatalf("start orphan: %v", err)
	}

	ag := New(Config{
		NodeID:        nodeID,
		StateDir:      t.TempDir(),
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	ag.CRI = criReg
	go func() { _ = ag.Run(ctx) }()

	// Initial syncSnapshot must detect sbx_orphan_boot via CRI.List() and tear it down.
	waitUntil(t, 5*time.Second, "orphan sandbox torn down", func() bool {
		_, err := rt.Status(ctx, "sbx_orphan_boot")
		return err != nil
	})
}
