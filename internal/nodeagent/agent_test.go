package nodeagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

type mockRuntime struct {
	kind model.RuntimeKind

	mu            sync.Mutex
	states        map[string]cri.RuntimeState
	configs       map[string]cri.SandboxConfig
	createCalls   int
	startCalls    int
	stopCalls     int
	pauseCalls    int
	hibernateCall int
	deleteCalls   int
	lastExecSpec  cri.ExecSpec
}

func newMockRuntime(kind model.RuntimeKind) *mockRuntime {
	return &mockRuntime{
		kind:    kind,
		states:  make(map[string]cri.RuntimeState),
		configs: make(map[string]cri.SandboxConfig),
	}
}

func (m *mockRuntime) Kind() model.RuntimeKind { return m.kind }

func (m *mockRuntime) Capabilities(_ context.Context) model.RuntimeCapability {
	return model.RuntimeCapability{
		Name:              m.kind,
		Available:         true,
		Version:           "mock-1.0",
		SupportsPause:     true,
		SupportsHibernate: true,
	}
}

func (m *mockRuntime) Create(_ context.Context, cfg cri.SandboxConfig) (*cri.Handle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	m.configs[cfg.ID] = cfg
	m.states[cfg.ID] = cri.StateCreated
	return &cri.Handle{
		SandboxID: cfg.ID,
		Runtime:   m.kind,
		State:     string(cri.StateCreated),
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (m *mockRuntime) Start(_ context.Context, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return cri.ErrNotFound
	}
	m.startCalls++
	m.states[sandboxID] = cri.StateRunning
	return nil
}

func (m *mockRuntime) Stop(_ context.Context, sandboxID string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return cri.ErrNotFound
	}
	m.stopCalls++
	m.states[sandboxID] = cri.StateStopped
	return nil
}

func (m *mockRuntime) Pause(_ context.Context, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return cri.ErrNotFound
	}
	m.pauseCalls++
	m.states[sandboxID] = cri.StatePaused
	return nil
}

func (m *mockRuntime) Resume(_ context.Context, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return cri.ErrNotFound
	}
	m.states[sandboxID] = cri.StateRunning
	return nil
}

func (m *mockRuntime) Hibernate(_ context.Context, sandboxID string, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return cri.ErrNotFound
	}
	m.hibernateCall++
	m.states[sandboxID] = cri.StateHibernated
	return nil
}

func (m *mockRuntime) Restore(_ context.Context, cfg cri.SandboxConfig, _ string) (*cri.Handle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[cfg.ID] = cri.StateRunning
	return &cri.Handle{SandboxID: cfg.ID, Runtime: m.kind}, nil
}

func (m *mockRuntime) Delete(_ context.Context, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return cri.ErrNotFound
	}
	m.deleteCalls++
	delete(m.states, sandboxID)
	delete(m.configs, sandboxID)
	return nil
}

func (m *mockRuntime) Status(_ context.Context, sandboxID string) (cri.RuntimeStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[sandboxID]
	if !ok {
		return cri.RuntimeStatus{}, cri.ErrNotFound
	}
	return cri.RuntimeStatus{
		SandboxID: sandboxID,
		Runtime:   m.kind,
		State:     st,
		UpdatedAt: time.Now().UTC(),
	}, nil
}

func (m *mockRuntime) List(_ context.Context) ([]cri.RuntimeStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]cri.RuntimeStatus, 0, len(m.states))
	for id, st := range m.states {
		out = append(out, cri.RuntimeStatus{
			SandboxID: id,
			Runtime:   m.kind,
			State:     st,
			UpdatedAt: time.Now().UTC(),
		})
	}
	return out, nil
}

func (m *mockRuntime) Exec(_ context.Context, _ string, _ cri.ExecSpec) (*cri.ExecResult, error) {
	return &cri.ExecResult{ExitCode: 0}, nil
}

func (m *mockRuntime) ExecStream(_ context.Context, sandboxID string, req cri.ExecSpec, stream io.ReadWriteCloser) error {
	m.mu.Lock()
	if _, ok := m.states[sandboxID]; !ok {
		m.mu.Unlock()
		return cri.ErrNotFound
	}
	m.lastExecSpec = req
	m.mu.Unlock()

	typ, payload, err := nodelink.ReadFrame(stream)
	if err != nil {
		return err
	}
	if typ != nodelink.FrameStdin {
		return errors.New("expected FrameStdin")
	}
	if err := nodelink.WriteFrame(stream, nodelink.FrameStdout, payload); err != nil {
		return err
	}
	return nodelink.WriteExitFrame(stream, 0)
}

func (m *mockRuntime) Console(_ context.Context, _ string, _, _ uint16, _ io.ReadWriteCloser) error {
	return nil
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestProbeHostCapacity(t *testing.T) {
	dir := t.TempDir()
	reserved := model.ResourceVector{
		MilliVCPU: 500,
		MemoryMB:  256,
		DiskMB:    512,
	}
	capVec, allocVec, _ := ProbeHostCapacityWithReserved(dir, reserved)

	wantCPU := int64(runtime.NumCPU()) * 1000
	if capVec.MilliVCPU != wantCPU {
		t.Fatalf("MilliVCPU = %d, want %d", capVec.MilliVCPU, wantCPU)
	}
	if capVec.MemoryMB <= 0 {
		t.Fatalf("expected positive MemoryMB, got %d", capVec.MemoryMB)
	}
	if capVec.DiskMB <= 0 {
		t.Fatalf("expected positive DiskMB from csi.DiskStats(stateDir), got %d", capVec.DiskMB)
	}
	wantAlloc := capVec.Sub(reserved).ClampNonNegative()
	if allocVec != wantAlloc {
		t.Fatalf("Allocatable = %+v, want %+v", allocVec, wantAlloc)
	}
}

func TestAgentEndToEndPipe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	metrics := telemetry.NewComputeMetrics(nil)
	hub := nodelink.NewHub(nodelink.HubConfig{
		Store:   st,
		Metrics: metrics,
	})
	defer hub.Close()

	const nodeID = "nod_local_test"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach in-process hub: %v", err)
	}

	rt := newMockRuntime(model.RuntimeFirecracker)
	criReg := cri.NewRegistry()
	if err := criReg.Register(rt); err != nil {
		t.Fatalf("register mock runtime: %v", err)
	}

	stateDir := t.TempDir()
	agent := New(Config{
		NodeID:        nodeID,
		NodeName:      "local-node-1",
		PoolID:        "default",
		Labels:        map[string]string{"zone": "local"},
		StateDir:      stateDir,
		PipeConn:      nodeConn,
		LeaseInterval: 100 * time.Millisecond,
	})
	agent.CRI = criReg
	agent.Metrics = metrics

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- agent.Run(ctx)
	}()

	// 1. Verify Node registration and NodeLease creation/renewal in store.Store.
	var regNode model.Node
	waitUntil(t, 5*time.Second, "node registered in store", func() bool {
		return st.Get(ctx, model.KindNode, nodeID, &regNode) == nil && regNode.Status.Capacity.MilliVCPU > 0
	})
	if len(regNode.Status.Runtimes) != 1 || regNode.Status.Runtimes[0].Name != model.RuntimeFirecracker {
		t.Fatalf("unexpected registered runtimes: %+v", regNode.Status.Runtimes)
	}

	leaseID := "nls_" + nodeID
	var lease1 model.NodeLease
	waitUntil(t, 5*time.Second, "node lease created", func() bool {
		return st.Get(ctx, model.KindNodeLease, leaseID, &lease1) == nil
	})
	var lease2 model.NodeLease
	waitUntil(t, 5*time.Second, "node lease renewed", func() bool {
		if err := st.Get(ctx, model.KindNodeLease, leaseID, &lease2); err != nil {
			return false
		}
		return lease2.Spec.RenewTime.After(lease1.Spec.RenewTime)
	})

	// 2. Bind a Sandbox -> triggers nodeagent Watch -> CRI.Create + CRI.Start -> Running (ObservedGeneration=1).
	now := time.Now().UTC()
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			ID:         "sbx_e2e_1",
			Name:       "dev-box",
			TenantID:   "ten_1",
			Finalizers: []string{model.FinalizerSandboxCleanup},
		},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			ImageRef:     "ubuntu-24.04",
			Resources: model.ResourceRequirements{
				Requests: model.ResourceVector{MilliVCPU: 1000, MemoryMB: 512, DiskMB: 2048},
				Limits:   model.ResourceVector{MilliVCPU: 1000, MemoryMB: 512, DiskMB: 2048},
			},
		},
		Binding: &model.SandboxBinding{
			NodeID:  nodeID,
			BoundAt: now,
			Epoch:   1,
		},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	var got model.Sandbox
	waitUntil(t, 5*time.Second, "sandbox Running with ObservedGeneration=1", func() bool {
		if err := st.Get(ctx, model.KindSandbox, sbx.ID, &got); err != nil {
			return false
		}
		return got.Status.Phase == "Running" && got.Status.ObservedGeneration == 1
	})

	rt.mu.Lock()
	if rt.createCalls != 1 || rt.startCalls != 1 {
		rt.mu.Unlock()
		t.Fatalf("expected create=1 start=1, got create=%d start=%d", rt.createCalls, rt.startCalls)
	}
	rt.mu.Unlock()

	// 3. Hub.OpenExec executes a binary stream through nodeagent to the mock cri.Runtime.
	execStream, err := hub.OpenExec(ctx, nodeID, nodelink.StreamHeader{
		SandboxID: sbx.ID,
		Command:   []string{"/bin/sh", "-c", "cat"},
		User:      "root",
		WorkDir:   "/workspace",
		Env:       map[string]string{"FOO": "bar"},
		TTY:       true,
	})
	if err != nil {
		t.Fatalf("Hub.OpenExec: %v", err)
	}
	binPayload := []byte{0x00, 0x01, 0x02, 0xff, 0xfe, 'h', 'i', 0x00, 0x7f}
	if err := nodelink.WriteFrame(execStream, nodelink.FrameStdin, binPayload); err != nil {
		t.Fatalf("write stdin frame: %v", err)
	}
	typ, outPayload, err := nodelink.ReadFrame(execStream)
	if err != nil {
		t.Fatalf("read stdout frame: %v", err)
	}
	if typ != nodelink.FrameStdout || !bytes.Equal(outPayload, binPayload) {
		t.Fatalf("unexpected stdout frame: type=%d payload=%x want=%x", typ, outPayload, binPayload)
	}
	exitTyp, exitPayload, err := nodelink.ReadFrame(execStream)
	if err != nil {
		t.Fatalf("read exit frame: %v", err)
	}
	if exitTyp != nodelink.FrameExit {
		t.Fatalf("expected FrameExit, got %d", exitTyp)
	}
	if code, err := nodelink.DecodeExitPayload(exitPayload); err != nil || code != 0 {
		t.Fatalf("unexpected exit code: %d err=%v", code, err)
	}
	_ = execStream.Close()

	rt.mu.Lock()
	if rt.lastExecSpec.User != "root" || rt.lastExecSpec.WorkDir != "/workspace" || !rt.lastExecSpec.TTY || rt.lastExecSpec.Env["FOO"] != "bar" {
		rt.mu.Unlock()
		t.Fatalf("exec spec not forwarded accurately: %+v", rt.lastExecSpec)
	}
	rt.mu.Unlock()

	// 4. Change DesiredState=Stopped -> CRI.Stop + ObservedGeneration=2.
	if err := st.Get(ctx, model.KindSandbox, sbx.ID, &got); err != nil {
		t.Fatalf("get sandbox before stop: %v", err)
	}
	_, err = st.UpdateSpec(ctx, model.KindSandbox, sbx.ID, got.ResourceVersion, func(cur json.RawMessage) (any, error) {
		var sp model.SandboxSpec
		if err := json.Unmarshal(cur, &sp); err != nil {
			return nil, err
		}
		sp.DesiredState = model.DesiredStateStopped
		return sp, nil
	})
	if err != nil {
		t.Fatalf("update sandbox DesiredState=Stopped: %v", err)
	}

	waitUntil(t, 5*time.Second, "sandbox Stopped with ObservedGeneration=2", func() bool {
		if err := st.Get(ctx, model.KindSandbox, sbx.ID, &got); err != nil {
			return false
		}
		return got.Status.Phase == "Stopped" && got.Status.ObservedGeneration == 2
	})

	rt.mu.Lock()
	if rt.stopCalls < 1 {
		rt.mu.Unlock()
		t.Fatalf("expected CRI.Stop to be called, got %d", rt.stopCalls)
	}
	rt.mu.Unlock()

	// 5. Delete Sandbox -> CRI.Delete + FinalizerSandboxCleanup removed + hard-deleted from store.Store.
	if _, err := st.Delete(ctx, model.KindSandbox, sbx.ID); err != nil {
		t.Fatalf("delete sandbox: %v", err)
	}

	waitUntil(t, 5*time.Second, "sandbox hard-deleted from store", func() bool {
		err := st.Get(ctx, model.KindSandbox, sbx.ID, &got)
		return errors.Is(err, store.ErrNotFound)
	})

	rt.mu.Lock()
	if rt.deleteCalls != 1 {
		rt.mu.Unlock()
		t.Fatalf("expected CRI.Delete=1, got %d", rt.deleteCalls)
	}
	rt.mu.Unlock()

	cancel()
	select {
	case err := <-runErrCh:
		if err != nil {
			t.Fatalf("agent.Run returned error on clean shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for agent.Run shutdown")
	}
}

func TestDiskTransferSparseSHA256(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_disk_test"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	stateDir := t.TempDir()
	agent := New(Config{
		NodeID:        nodeID,
		StateDir:      stateDir,
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})

	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	// Create a 3 MiB sparse source disk with data at offset 0 and offset 2 MiB (1 MiB hole in the middle).
	srcPath := filepath.Join(t.TempDir(), "src.ext4")
	srcFile, err := os.Create(srcPath)
	if err != nil {
		t.Fatalf("create src disk: %v", err)
	}
	if err := srcFile.Truncate(3 * 1024 * 1024); err != nil {
		t.Fatalf("truncate src disk: %v", err)
	}
	if _, err := srcFile.WriteAt([]byte("HEADER-BLOCK-DATA"), 0); err != nil {
		t.Fatalf("write header: %v", err)
	}
	if _, err := srcFile.WriteAt([]byte("TAIL-BLOCK-DATA"), 2*1024*1024+128); err != nil {
		t.Fatalf("write tail: %v", err)
	}
	_ = srcFile.Close()

	stream, err := hub.OpenDiskTransfer(ctx, nodeID, nodelink.StreamHeader{
		SandboxID:   "sbx_mig_1",
		MigrationID: "mig_1",
	})
	if err != nil {
		t.Fatalf("OpenDiskTransfer: %v", err)
	}
	if err := PushSparseDisk(ctx, stream, srcPath); err != nil {
		t.Fatalf("PushSparseDisk: %v", err)
	}
	_ = stream.Close()

	dstPath := filepath.Join(stateDir, "sandboxes", "sbx_mig_1", "rootfs.ext4")
	migratingPath := filepath.Join(stateDir, "sandboxes", "sbx_mig_1", "rootfs.migrating")

	if _, err := os.Stat(migratingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected migrating file to be atomically renamed away, stat err=%v", err)
	}

	wantBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatalf("read src: %v", err)
	}
	gotBytes, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read dst: %v", err)
	}
	if !bytes.Equal(wantBytes, gotBytes) {
		t.Fatalf("transferred disk content mismatch (want %d bytes, got %d bytes)", len(wantBytes), len(gotBytes))
	}
}
