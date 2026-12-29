package nodeagent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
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
		return cur.Status.Phase == "Running"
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
