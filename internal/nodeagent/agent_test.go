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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cni"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/csi"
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
	pids          map[string]int
	createCalls   int
	startCalls    int
	stopCalls     int
	pauseCalls    int
	hibernateCall int
	deleteCalls   int
	lastExecSpec  cri.ExecSpec
	execResult    *cri.ExecResult
}

func newMockRuntime(kind model.RuntimeKind) *mockRuntime {
	return &mockRuntime{
		kind:    kind,
		states:  make(map[string]cri.RuntimeState),
		configs: make(map[string]cri.SandboxConfig),
		pids:    make(map[string]int),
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
		PID:       m.pids[sandboxID],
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

func (m *mockRuntime) Exec(_ context.Context, sandboxID string, req cri.ExecSpec) (*cri.ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.states[sandboxID]; !ok {
		return nil, cri.ErrNotFound
	}
	m.lastExecSpec = req
	if m.execResult != nil {
		cp := *m.execResult
		return &cp, nil
	}
	return &cri.ExecResult{
		ExitCode: 0,
		Stdout:   append([]byte(nil), req.Stdin...),
	}, nil
}

func (m *mockRuntime) ExecStream(_ context.Context, sandboxID string, req cri.ExecSpec, stream io.ReadWriteCloser) error {
	m.mu.Lock()
	if _, ok := m.states[sandboxID]; !ok {
		m.mu.Unlock()
		return cri.ErrNotFound
	}
	m.lastExecSpec = req
	m.mu.Unlock()

	buf := make([]byte, 4096)
	n, err := stream.Read(buf)
	if err != nil {
		return err
	}
	if _, err := stream.Write(buf[:n]); err != nil {
		return err
	}
	return stream.Close()
}

func (m *mockRuntime) Console(_ context.Context, sandboxID string, _, _ uint16, stream io.ReadWriteCloser) error {
	m.mu.Lock()
	if _, ok := m.states[sandboxID]; !ok {
		m.mu.Unlock()
		return cri.ErrNotFound
	}
	m.mu.Unlock()

	buf := make([]byte, 4096)
	n, err := stream.Read(buf)
	if err != nil {
		return err
	}
	if _, err := stream.Write(buf[:n]); err != nil {
		return err
	}
	return stream.Close()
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

func TestExecStreamNonTTYAndConsoleFraming(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_exec_framing"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	rt := newMockRuntime(model.RuntimePodman)
	rt.execResult = &cri.ExecResult{
		ExitCode: 42,
		Stdout:   []byte("hello-stdout"),
		Stderr:   []byte("hello-stderr"),
	}
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	agent := New(Config{
		NodeID:        nodeID,
		StateDir:      t.TempDir(),
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	agent.CRI = criReg
	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_exec_1", Name: "exec-box", TenantID: "ten_1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimePodman},
		Binding:    &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	waitUntil(t, 3*time.Second, "sandbox running", func() bool {
		var cur model.Sandbox
		return st.Get(ctx, model.KindSandbox, sbx.ID, &cur) == nil && cur.Status.Phase == "Running"
	})

	// 1. Non-TTY exec: FrameStdin + EOF -> FrameStdout + FrameStderr + FrameExit(42).
	stream, err := hub.OpenExec(ctx, nodeID, nodelink.StreamHeader{
		SandboxID: sbx.ID,
		Command:   []string{"/bin/sh", "-c", "echo hi"},
		TTY:       false,
	})
	if err != nil {
		t.Fatalf("OpenExec(non-TTY): %v", err)
	}
	if err := nodelink.WriteFrame(stream, nodelink.FrameStdin, []byte("input-data")); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	if err := nodelink.WriteFrame(stream, nodelink.FrameStdin, nil); err != nil {
		t.Fatalf("write stdin eof: %v", err)
	}

	var gotOut, gotErr []byte
	var gotExit int32 = -1
	for {
		typ, payload, err := nodelink.ReadFrame(stream)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		switch typ {
		case nodelink.FrameStdout:
			gotOut = append(gotOut, payload...)
		case nodelink.FrameStderr:
			gotErr = append(gotErr, payload...)
		case nodelink.FrameExit:
			code, decErr := nodelink.DecodeExitPayload(payload)
			if decErr != nil {
				t.Fatalf("DecodeExitPayload: %v", decErr)
			}
			gotExit = code
		case nodelink.FrameError:
			t.Fatalf("unexpected FrameError: %s", string(payload))
		}
		if typ == nodelink.FrameExit {
			break
		}
	}
	_ = stream.Close()

	if string(gotOut) != "hello-stdout" || string(gotErr) != "hello-stderr" || gotExit != 42 {
		t.Fatalf("unexpected exec response: stdout=%q stderr=%q exit=%d", gotOut, gotErr, gotExit)
	}
	rt.mu.Lock()
	if string(rt.lastExecSpec.Stdin) != "input-data" {
		rt.mu.Unlock()
		t.Fatalf("expected spec.Stdin=%q, got %q", "input-data", rt.lastExecSpec.Stdin)
	}
	rt.mu.Unlock()

	// 2. Console TTY framing: FrameResize + FrameStdin -> FrameStdout + FrameExit(0).
	cStream, err := hub.OpenConsole(ctx, nodeID, nodelink.StreamHeader{
		SandboxID: sbx.ID,
		TTY:       true,
		Rows:      30,
		Cols:      100,
	})
	if err != nil {
		t.Fatalf("OpenConsole: %v", err)
	}
	if err := nodelink.WriteResizeFrame(cStream, 40, 120); err != nil {
		t.Fatalf("WriteResizeFrame: %v", err)
	}
	if err := nodelink.WriteFrame(cStream, nodelink.FrameStdin, []byte("tty-hello")); err != nil {
		t.Fatalf("write console stdin: %v", err)
	}
	typ, payload, err := nodelink.ReadFrame(cStream)
	if err != nil || typ != nodelink.FrameStdout || string(payload) != "tty-hello" {
		t.Fatalf("unexpected console stdout: typ=%d payload=%q err=%v", typ, payload, err)
	}
	typ, payload, err = nodelink.ReadFrame(cStream)
	if err != nil || typ != nodelink.FrameExit {
		t.Fatalf("expected console FrameExit, got typ=%d err=%v", typ, err)
	}
	if code, err := nodelink.DecodeExitPayload(payload); err != nil || code != 0 {
		t.Fatalf("expected console exit 0, got %d err=%v", code, err)
	}
	_ = cStream.Close()
}

func TestDiskTransferPullMissingRootfsCleanEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_disk_eof"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	agent := New(Config{
		NodeID:        nodeID,
		StateDir:      t.TempDir(),
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	stream, err := hub.OpenDiskTransfer(ctx, nodeID, nodelink.StreamHeader{
		SandboxID:   "sbx_podman_no_rootfs",
		MigrationID: "mig_podman_1",
	})
	if err != nil {
		t.Fatalf("OpenDiskTransfer: %v", err)
	}
	defer stream.Close()

	if _, err := stream.Write([]byte{DiskTransferModePull}); err != nil {
		t.Fatalf("write pull mode: %v", err)
	}
	status, err := ReadDiskTransferPullStatus(stream)
	if err != nil {
		t.Fatalf("ReadDiskTransferPullStatus on missing rootfs pull: %v", err)
	}
	if status != DiskTransferPullStatusNoDisk {
		t.Fatalf("expected DiskTransferPullStatusNoDisk (%d) for missing rootfs.ext4, got %d", DiskTransferPullStatusNoDisk, status)
	}
	data, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("ReadAll after no-disk status: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("expected 0 trailing bytes after no-disk status, got %d bytes", len(data))
	}
}

type fakeCNINetlink struct {
	mu       sync.Mutex
	vethPIDs map[string]int
}

func (f *fakeCNINetlink) EnsureBridge(vni uint32, _ string, _ int) (string, error) {
	return cni.BridgeName(vni), nil
}
func (f *fakeCNINetlink) DeleteBridge(uint32) error { return nil }
func (f *fakeCNINetlink) EnsureTAP(sandboxID, _ string, _ int) (string, error) {
	return cni.TAPName(sandboxID), nil
}
func (f *fakeCNINetlink) EnsureVethPair(sandboxID, _ string, netnsPID int, _, _, _ string, _ int) (string, error) {
	f.mu.Lock()
	if f.vethPIDs == nil {
		f.vethPIDs = make(map[string]int)
	}
	f.vethPIDs[sandboxID] = netnsPID
	f.mu.Unlock()
	return cni.VethName(sandboxID), nil
}
func (f *fakeCNINetlink) DeleteInterface(string) error             { return nil }
func (f *fakeCNINetlink) ListComputeInterfaces() ([]string, error) { return nil, nil }

type fakeCNIFirewall struct {
	mu        sync.Mutex
	lastState cni.PolicyState
}

func (f *fakeCNIFirewall) Apply(state cni.PolicyState) error {
	f.mu.Lock()
	f.lastState = state
	f.mu.Unlock()
	return nil
}
func (f *fakeCNIFirewall) FlushTable() error { return nil }

type fakeCNIWGBackend struct {
	mu      sync.Mutex
	ensured int
	peers   map[string]cni.WireGuardPeer
}

func (f *fakeCNIWGBackend) EnsureDevice(cni.WireGuardConfig) error {
	f.mu.Lock()
	f.ensured++
	f.mu.Unlock()
	return nil
}
func (f *fakeCNIWGBackend) UpsertPeer(_ string, peer cni.WireGuardPeer) error {
	f.mu.Lock()
	if f.peers == nil {
		f.peers = make(map[string]cni.WireGuardPeer)
	}
	f.peers[peer.PublicKey] = peer
	f.mu.Unlock()
	return nil
}
func (f *fakeCNIWGBackend) RemovePeer(_, pub string) error {
	f.mu.Lock()
	delete(f.peers, pub)
	f.mu.Unlock()
	return nil
}
func (f *fakeCNIWGBackend) ReplaceRoute(string, string) error { return nil }
func (f *fakeCNIWGBackend) DeleteRoute(string, string) error  { return nil }
func (f *fakeCNIWGBackend) DeleteDevice(string) error         { return nil }

func TestPodmanNetnsPIDPropagationAndWireGuardPubKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_podman_cni"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	stateDir := t.TempDir()
	nl := &fakeCNINetlink{}
	fw := &fakeCNIFirewall{}
	wg := &fakeCNIWGBackend{}
	cniMgr, err := cni.NewManager(cni.ManagerConfig{
		StateDir:         stateDir,
		NodeID:           nodeID,
		Netlink:          nl,
		Firewall:         fw,
		WireGuardBackend: wg,
		DisableDNS:       true,
	})
	if err != nil {
		t.Fatalf("cni.NewManager: %v", err)
	}

	rt := newMockRuntime(model.RuntimePodman)
	rt.pids["sbx_pod_1"] = 4242
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	agent := New(Config{
		NodeID:            nodeID,
		NodeName:          "worker-1",
		StateDir:          stateDir,
		PipeConn:          nodeConn,
		WireGuardEndpoint: "10.0.0.10:51820",
		LeaseInterval:     time.Second,
	})
	agent.CRI = criReg
	agent.CNI = cniMgr
	go func() { _ = agent.Run(ctx) }()

	// 1. Verify Node registration automatically reports WireGuardPubKey from CNI and WireGuardEndpoint.
	var regNode model.Node
	waitUntil(t, 5*time.Second, "node registered with WireGuardPubKey", func() bool {
		return st.Get(ctx, model.KindNode, nodeID, &regNode) == nil && regNode.Status.WireGuardPubKey != ""
	})
	if regNode.Status.WireGuardPubKey != cniMgr.WireGuardPublicKey() {
		t.Fatalf("WireGuardPubKey = %q, want %q", regNode.Status.WireGuardPubKey, cniMgr.WireGuardPublicKey())
	}
	if regNode.Status.WireGuardEndpoint != "10.0.0.10:51820" {
		t.Fatalf("WireGuardEndpoint = %q, want 10.0.0.10:51820", regNode.Status.WireGuardEndpoint)
	}

	// 2. Seed a network, local Podman sandbox + endpoint, and a remote peer node + remote endpoint.
	nw := model.Network{
		ObjectMeta: model.ObjectMeta{ID: "net_1", Name: "default", TenantID: "ten_1"},
		Spec:       model.NetworkSpec{CIDR: "10.88.0.0/24", Gateway: "10.88.0.1", VNI: 100, Mode: model.NetworkModeOverlay},
	}
	if err := st.Create(ctx, model.KindNetwork, &nw); err != nil {
		t.Fatalf("create network: %v", err)
	}
	epLocal := model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{ID: "ep_local", Name: "pod-1", TenantID: "ten_1"},
		Spec: model.NetworkEndpointSpec{
			SandboxID: "sbx_pod_1",
			NetworkID: nw.ID,
			NodeID:    nodeID,
			IP:        "10.88.0.2",
			MAC:       "02:00:0a:58:00:02",
			Gateway:   "10.88.0.1",
		},
	}
	if err := st.Create(ctx, model.KindNetworkEndpoint, &epLocal); err != nil {
		t.Fatalf("create local endpoint: %v", err)
	}
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_pod_1", Name: "pod-1", TenantID: "ten_1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimePodman},
		Binding:    &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create podman sandbox: %v", err)
	}

	waitUntil(t, 5*time.Second, "EnsureVethPair called with Podman NetnsPID=4242", func() bool {
		nl.mu.Lock()
		pid := nl.vethPIDs["sbx_pod_1"]
		nl.mu.Unlock()
		return pid == 4242
	})

	fw.mu.Lock()
	hasPodmanL2 := false
	for _, ep := range fw.lastState.Endpoints {
		if ep.SandboxID == "sbx_pod_1" && strings.HasPrefix(ep.IfName, cni.VethPrefix) {
			hasPodmanL2 = true
		}
	}
	fw.mu.Unlock()
	if !hasPodmanL2 {
		t.Fatalf("expected Podman endpoint in nftables PolicyState for L2 anti-spoof, got %+v", fw.lastState.Endpoints)
	}

	// 3. Create remote peer node + remote endpoint in store.Store and verify nodelink delivers
	// them to nodeagent and WireGuard AllowedIPs include both peer mesh /32 and remote endpoint /32.
	_, peerPub, _ := cni.GenerateWireGuardKeyPair()
	remoteNode := model.Node{
		ObjectMeta: model.ObjectMeta{ID: "nod_remote", Name: "worker-2"},
		Status: model.NodeStatus{
			Phase:             "Ready",
			WireGuardPubKey:   peerPub,
			WireGuardEndpoint: "10.0.0.11:51820",
		},
	}
	if err := st.Create(ctx, model.KindNode, &remoteNode); err != nil {
		t.Fatalf("create remote node: %v", err)
	}
	remoteEP := model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{ID: "ep_remote", Name: "pod-2", TenantID: "ten_1"},
		Spec: model.NetworkEndpointSpec{
			SandboxID: "sbx_pod_2",
			NetworkID: nw.ID,
			NodeID:    "nod_remote",
			IP:        "10.88.0.3",
		},
	}
	if err := st.Create(ctx, model.KindNetworkEndpoint, &remoteEP); err != nil {
		t.Fatalf("create remote endpoint: %v", err)
	}

	wantMesh := cni.WireGuardMeshHostCIDR("nod_remote")
	waitUntil(t, 5*time.Second, "remote WireGuard peer configured with mesh + endpoint AllowedIPs", func() bool {
		wg.mu.Lock()
		peer, ok := wg.peers[peerPub]
		wg.mu.Unlock()
		return ok && slices.Contains(peer.AllowedIPs, wantMesh) && slices.Contains(peer.AllowedIPs, "10.88.0.3/32")
	})
}

type fakeVolumeDriver struct {
	name string
}

func (d *fakeVolumeDriver) Name() string { return d.name }
func (d *fakeVolumeDriver) Create(_ context.Context, id string, _ int64) (string, error) {
	return "/tmp/" + id, nil
}
func (d *fakeVolumeDriver) Resize(_ context.Context, _ string, _ int64) error { return nil }
func (d *fakeVolumeDriver) Delete(_ context.Context, _ string) error          { return nil }
func (d *fakeVolumeDriver) RestoreFromSnapshot(_ context.Context, id, _ string) (string, error) {
	return "/tmp/" + id, nil
}
func (d *fakeVolumeDriver) Path(id string) string { return "/tmp/" + id }
func (d *fakeVolumeDriver) Snapshot(_ context.Context, volumeID, snapshotID string) (csi.SnapshotMeta, error) {
	return csi.SnapshotMeta{
		SnapshotID: snapshotID,
		VolumeID:   volumeID,
		Path:       "/tmp/" + snapshotID + ".snap",
		SizeBytes:  16 * 1024 * 1024,
		Digest:     "sha256:deadbeef",
		CreatedAt:  time.Now().UTC(),
	}, nil
}

func TestVolumeSnapshotConvergence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_snap_test"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	volMgr := csi.NewVolumeManager()
	_ = volMgr.RegisterDriver(&fakeVolumeDriver{name: "local-ext4"})

	agent := New(Config{
		NodeID:        nodeID,
		StateDir:      t.TempDir(),
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	agent.Volumes = volMgr
	go func() { _ = agent.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	snap := model.VolumeSnapshot{
		ObjectMeta: model.ObjectMeta{
			ID:       "vsn_test_1",
			Name:     "snap-1",
			TenantID: "ten_1",
		},
		Spec: model.VolumeSnapshotSpec{
			VolumeID: "vol_test_1",
			NodeID:   nodeID,
		},
		Status: model.VolumeSnapshotStatus{
			Phase: "Pending",
		},
	}
	if err := st.Create(ctx, model.KindVolumeSnapshot, &snap); err != nil {
		t.Fatalf("create volume snapshot: %v", err)
	}

	var got model.VolumeSnapshot
	waitUntil(t, 5*time.Second, "volume snapshot converges to Ready", func() bool {
		return st.Get(ctx, model.KindVolumeSnapshot, snap.ID, &got) == nil && got.Status.Phase == "Ready"
	})
	if got.Status.SizeMB != 16 || got.Status.Digest != "sha256:deadbeef" {
		t.Fatalf("unexpected snapshot status: sizeMB=%d digest=%q", got.Status.SizeMB, got.Status.Digest)
	}
}

func TestPodmanDefaultImageAndVethCoordination(t *testing.T) {
	ag := New(Config{NodeID: "nod_1", StateDir: t.TempDir()})
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_pod_default", Name: "demo"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimePodman},
	}
	ag.cacheMu.Lock()
	ag.sandboxes[sbx.ID] = sbx
	ag.networks["net_1"] = model.Network{
		ObjectMeta: model.ObjectMeta{ID: "net_1"},
		Spec:       model.NetworkSpec{CIDR: "10.100.0.0/24", Gateway: "10.100.0.1", VNI: 100},
	}
	ag.endpoints["ep_1"] = model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{ID: "ep_1"},
		Spec: model.NetworkEndpointSpec{
			SandboxID: sbx.ID,
			NetworkID: "net_1",
			NodeID:    "nod_1",
			IP:        "10.100.0.2",
			MAC:       "02:00:0a:64:00:02",
			Gateway:   "10.100.0.1",
		},
	}
	ag.cacheMu.Unlock()

	att, _, hasEP := ag.buildSandboxNetworkAttachment(sbx.ID)
	if !hasEP {
		t.Fatal("expected hasEP=true")
	}
	if att.VethName != cni.VethName(sbx.ID) {
		t.Errorf("VethName = %q, want %q", att.VethName, cni.VethName(sbx.ID))
	}
	if att.BridgeName != "cmpbr-100" || att.IP != "10.100.0.2" || att.CIDR != "10.100.0.0/24" {
		t.Errorf("unexpected NetworkAttachment: %+v", att)
	}

	cfg := ag.buildSandboxConfig(sbx, "", nil, att)
	if cfg.ImageRef != "docker.io/library/alpine:3.20" {
		t.Errorf("ImageRef = %q, want docker.io/library/alpine:3.20", cfg.ImageRef)
	}
}

func TestConvergeSandboxWaitsForNetworkEndpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := nodelink.NewHub(nodelink.HubConfig{Store: st})
	defer hub.Close()

	const nodeID = "nod_net_race"
	hubConn, nodeConn := nodelink.PipeTransport()
	if err := hub.AttachInProcess(ctx, nodeID, hubConn); err != nil {
		t.Fatalf("attach hub: %v", err)
	}

	rt := newMockRuntime(model.RuntimeFirecracker)
	criReg := cri.NewRegistry()
	_ = criReg.Register(rt)

	ag := New(Config{
		NodeID:        nodeID,
		StateDir:      t.TempDir(),
		PipeConn:      nodeConn,
		LeaseInterval: time.Second,
	})
	ag.CRI = criReg
	go func() { _ = ag.Run(ctx) }()

	waitUntil(t, 3*time.Second, "node connected", func() bool {
		return hub.IsConnected(nodeID)
	})

	nw := model.Network{
		ObjectMeta: model.ObjectMeta{ID: "net_race", Name: "mesh", TenantID: "ten_1"},
		Spec:       model.NetworkSpec{CIDR: "10.200.0.0/24", Gateway: "10.200.0.1", VNI: 100, Mode: model.NetworkModeShared},
	}
	if err := st.Create(ctx, model.KindNetwork, &nw); err != nil {
		t.Fatalf("create network: %v", err)
	}

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_race_1", Name: "race-vm", TenantID: "ten_1"},
		Spec: model.SandboxSpec{
			DesiredState: model.DesiredStateRunning,
			Runtime:      model.RuntimeFirecracker,
			Networks:     []model.SandboxNetworkRef{{NetworkID: nw.ID}},
		},
		Binding: &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := st.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	// Wait until nodeagent reports WaitingForEndpoint and verify CRI was NOT called yet.
	waitUntil(t, 3*time.Second, "sandbox WaitingForEndpoint", func() bool {
		var cur model.Sandbox
		return st.Get(ctx, model.KindSandbox, sbx.ID, &cur) == nil && cur.Status.Reason == "WaitingForEndpoint"
	})
	rt.mu.Lock()
	if rt.createCalls != 0 || rt.startCalls != 0 {
		rt.mu.Unlock()
		t.Fatalf("expected 0 CRI Create/Start calls before NetworkEndpoint exists, got create=%d start=%d", rt.createCalls, rt.startCalls)
	}
	rt.mu.Unlock()

	// Now allocate the NetworkEndpoint -> nodeagent should converge sandbox to Running with IP/MAC.
	ep := model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{ID: "ep_race_1", Name: "race-vm", TenantID: "ten_1"},
		Spec: model.NetworkEndpointSpec{
			SandboxID: sbx.ID,
			NetworkID: nw.ID,
			NodeID:    nodeID,
			IP:        "10.200.0.2",
			MAC:       "02:42:0a:c8:00:02",
			Gateway:   "10.200.0.1",
		},
	}
	if err := st.Create(ctx, model.KindNetworkEndpoint, &ep); err != nil {
		t.Fatalf("create endpoint: %v", err)
	}

	var got model.Sandbox
	waitUntil(t, 5*time.Second, "sandbox Running with endpoint", func() bool {
		return st.Get(ctx, model.KindSandbox, sbx.ID, &got) == nil &&
			got.Status.Phase == "Running" &&
			got.Status.Endpoints.OverlayIP == "10.200.0.2"
	})

	rt.mu.Lock()
	cfg := rt.configs[sbx.ID]
	rt.mu.Unlock()
	if cfg.Network.IP != "10.200.0.2" || cfg.Network.MAC != "02:42:0a:c8:00:02" {
		t.Fatalf("VM booted with wrong network config: %+v", cfg.Network)
	}
}
