package sandbox

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/runtime"
)

type fakeDriver struct {
	kind runtime.Kind
	caps runtime.Capabilities

	mu            sync.Mutex
	calls         []string
	activeSame    atomic.Int32
	maxActiveSame atomic.Int32

	prepareFn func(context.Context, runtime.SandboxSpec) (*runtime.PreparedSandbox, error)
	startFn   func(context.Context, *runtime.PreparedSandbox, *runtime.NetAttachment) (runtime.RuntimeHandle, error)
	stopFn    func(context.Context, *runtime.SandboxInstance, time.Duration) error
	deleteFn  func(context.Context, *runtime.SandboxInstance) error
	statusFn  func(context.Context, *runtime.SandboxInstance) (runtime.RuntimeState, error)
	execFn    func(context.Context, *runtime.SandboxInstance, runtime.ExecRequest) (runtime.ExecResult, error)
	consoleFn func(context.Context, *runtime.SandboxInstance, runtime.ConsoleOpts) (io.ReadWriteCloser, error)
	exportFn  func(context.Context, *runtime.SandboxInstance, runtime.ExportDest) (runtime.ExportResult, error)
	suspendFn func(context.Context, *runtime.SandboxInstance, runtime.SuspendDest) (runtime.SuspendResult, error)
	resumeFn  func(context.Context, runtime.SandboxSpec, runtime.SuspendDest, *runtime.NetAttachment) (runtime.RuntimeHandle, error)
	reconFn   func(context.Context, []runtime.SandboxInstance) ([]runtime.ReconcileEvent, error)
}

func (f *fakeDriver) record(op string) {
	f.mu.Lock()
	f.calls = append(f.calls, op)
	f.mu.Unlock()
}

func (f *fakeDriver) Kind() runtime.Kind                         { return f.kind }
func (f *fakeDriver) Probe(context.Context) runtime.Capabilities { return f.caps }

func (f *fakeDriver) Prepare(ctx context.Context, spec runtime.SandboxSpec) (*runtime.PreparedSandbox, error) {
	f.record("prepare:" + spec.ID)
	if f.prepareFn != nil {
		return f.prepareFn(ctx, spec)
	}
	return &runtime.PreparedSandbox{ID: spec.ID, Kind: f.kind}, nil
}

func (f *fakeDriver) Start(ctx context.Context, prep *runtime.PreparedSandbox, net *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	f.record("start:" + prep.ID)
	if f.startFn != nil {
		return f.startFn(ctx, prep, net)
	}
	return runtime.RuntimeHandle{PID: 100, RuntimeID: prep.ID}, nil
}

func (f *fakeDriver) Stop(ctx context.Context, inst *runtime.SandboxInstance, timeout time.Duration) error {
	f.record("stop:" + inst.ID)
	if f.stopFn != nil {
		return f.stopFn(ctx, inst, timeout)
	}
	return nil
}

func (f *fakeDriver) Delete(ctx context.Context, inst *runtime.SandboxInstance) error {
	f.record("delete:" + inst.ID)
	if f.deleteFn != nil {
		return f.deleteFn(ctx, inst)
	}
	return nil
}

func (f *fakeDriver) Status(ctx context.Context, inst *runtime.SandboxInstance) (runtime.RuntimeState, error) {
	f.record("status:" + inst.ID)
	if f.statusFn != nil {
		return f.statusFn(ctx, inst)
	}
	return runtime.NewRuntimeState(runtime.StateRunning, inst.Handle.PID, "ok"), nil
}

func (f *fakeDriver) Reconcile(ctx context.Context, known []runtime.SandboxInstance) ([]runtime.ReconcileEvent, error) {
	f.record("reconcile")
	if f.reconFn != nil {
		return f.reconFn(ctx, known)
	}
	out := make([]runtime.ReconcileEvent, 0, len(known))
	for _, k := range known {
		out = append(out, runtime.ReconcileEvent{
			SandboxID: k.ID,
			Kind:      f.kind,
			State:     runtime.NewRuntimeState(runtime.StateRunning, k.Handle.PID, "ok"),
			Action:    "none",
		})
	}
	return out, nil
}

func (f *fakeDriver) Exec(ctx context.Context, inst *runtime.SandboxInstance, req runtime.ExecRequest) (runtime.ExecResult, error) {
	f.record("exec:" + inst.ID)
	if f.execFn != nil {
		return f.execFn(ctx, inst, req)
	}
	return runtime.ExecResult{ExitCode: 0, Stdout: []byte(strings.Join(req.Command, " "))}, nil
}

func (f *fakeDriver) OpenConsole(ctx context.Context, inst *runtime.SandboxInstance, opts runtime.ConsoleOpts) (io.ReadWriteCloser, error) {
	f.record("console:" + inst.ID)
	if f.consoleFn != nil {
		return f.consoleFn(ctx, inst, opts)
	}
	return nil, runtime.ErrUnsupported
}

func (f *fakeDriver) ExportTemplate(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.ExportDest) (runtime.ExportResult, error) {
	f.record("export:" + inst.ID)
	if f.exportFn != nil {
		return f.exportFn(ctx, inst, dest)
	}
	return runtime.ExportResult{Path: dest.OutputPath, Digest: "sha256:abc", SizeBytes: 128, Format: "ext4"}, nil
}

func (f *fakeDriver) Suspend(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.SuspendDest) (runtime.SuspendResult, error) {
	f.record("suspend:" + inst.ID)
	if f.suspendFn != nil {
		return f.suspendFn(ctx, inst, dest)
	}
	return runtime.SuspendResult{SnapshotPath: dest.SnapshotPath, MemFilePath: dest.MemFilePath, SizeBytes: 256}, nil
}

func (f *fakeDriver) Resume(ctx context.Context, spec runtime.SandboxSpec, src runtime.SuspendDest, net *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	f.record("resume:" + spec.ID)
	if f.resumeFn != nil {
		return f.resumeFn(ctx, spec, src, net)
	}
	return runtime.RuntimeHandle{PID: 200, RuntimeID: spec.ID}, nil
}

func TestMultiRuntimeDispatchAndHooks(t *testing.T) {
	ctx := context.Background()
	fc := &fakeDriver{
		kind: runtime.KindFirecracker,
		caps: runtime.Capabilities{
			Kind:               runtime.KindFirecracker,
			Available:          true,
			SupportsSuspend:    true,
			SupportsDiskExport: true,
			SupportsConsole:    true,
		},
	}
	podman := &fakeDriver{
		kind: runtime.KindPodman,
		caps: runtime.Capabilities{
			Kind:               runtime.KindPodman,
			Available:          true,
			SupportsSuspend:    false,
			SupportsDiskExport: false,
			SupportsConsole:    false,
		},
	}

	var mu sync.Mutex
	var transitions []string
	var errs []string

	svc := NewService(runtime.NewRegistry(fc, podman), WithHooks(Hooks{
		OnStateChange: func(_ context.Context, id string, kind runtime.Kind, state runtime.RuntimeState) {
			mu.Lock()
			transitions = append(transitions, string(kind)+":"+id+":"+string(state.State()))
			mu.Unlock()
		},
		OnError: func(_ context.Context, id, op string, err error) {
			mu.Lock()
			errs = append(errs, id+":"+op+":"+err.Error())
			mu.Unlock()
		},
	}))

	caps := svc.ProbeCapabilities(ctx)
	if len(caps) != 2 || !caps[runtime.KindFirecracker].SupportsSuspend || caps[runtime.KindPodman].SupportsSuspend {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if svc.DefaultKind(ctx) != runtime.KindFirecracker {
		t.Fatalf("expected default kind firecracker")
	}

	// Default kind dispatch (empty Kind -> Firecracker)
	prepFC, err := svc.Prepare(ctx, runtime.SandboxSpec{ID: "fc-1"})
	if err != nil || prepFC.Kind != runtime.KindFirecracker {
		t.Fatalf("Prepare fc-1 = %+v, %v", prepFC, err)
	}
	hFC, err := svc.Start(ctx, prepFC, nil)
	if err != nil {
		t.Fatalf("Start fc-1: %v", err)
	}
	instFC := &runtime.SandboxInstance{ID: "fc-1", Kind: runtime.KindFirecracker, Handle: hFC}

	if _, err := svc.Suspend(ctx, instFC, runtime.SuspendDest{SnapshotPath: "s", MemFilePath: "m"}); err != nil {
		t.Fatalf("Suspend fc-1: %v", err)
	}
	if _, err := svc.Resume(ctx, runtime.SandboxSpec{ID: "fc-1", Kind: runtime.KindFirecracker}, runtime.SuspendDest{SnapshotPath: "s", MemFilePath: "m"}, nil); err != nil {
		t.Fatalf("Resume fc-1: %v", err)
	}
	if _, err := svc.ExportTemplate(ctx, instFC, runtime.ExportDest{OutputPath: "/tmp/out.ext4"}); err != nil {
		t.Fatalf("ExportTemplate fc-1: %v", err)
	}
	if err := svc.Stop(ctx, instFC, time.Second); err != nil {
		t.Fatalf("Stop fc-1: %v", err)
	}
	if err := svc.Delete(ctx, instFC); err != nil {
		t.Fatalf("Delete fc-1: %v", err)
	}

	// Podman dispatch + capability gating
	prepPM, err := svc.Prepare(ctx, runtime.SandboxSpec{ID: "pm-1", Kind: runtime.KindPodman})
	if err != nil || prepPM.Kind != runtime.KindPodman {
		t.Fatalf("Prepare pm-1 = %+v, %v", prepPM, err)
	}
	hPM, err := svc.Start(ctx, prepPM, nil)
	if err != nil {
		t.Fatalf("Start pm-1: %v", err)
	}
	instPM := &runtime.SandboxInstance{ID: "pm-1", Kind: runtime.KindPodman, Handle: hPM}

	if _, err := svc.Suspend(ctx, instPM, runtime.SuspendDest{Dir: "/tmp"}); !errors.Is(err, runtime.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for podman Suspend, got %v", err)
	}
	if _, err := svc.Resume(ctx, runtime.SandboxSpec{ID: "pm-1", Kind: runtime.KindPodman}, runtime.SuspendDest{Dir: "/tmp"}, nil); !errors.Is(err, runtime.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for podman Resume, got %v", err)
	}
	if _, err := svc.ExportTemplate(ctx, instPM, runtime.ExportDest{OutputPath: "/tmp/p"}); !errors.Is(err, runtime.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for podman ExportTemplate, got %v", err)
	}
	if _, err := svc.OpenConsole(ctx, instPM, runtime.ConsoleOpts{}); !errors.Is(err, runtime.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for podman OpenConsole, got %v", err)
	}
	execRes, err := svc.Exec(ctx, instPM, runtime.ExecRequest{Command: []string{"echo", "ok"}})
	if err != nil || string(execRes.Stdout) != "echo ok" {
		t.Fatalf("Exec pm-1 = %+v, %v", execRes, err)
	}

	// Reconcile mixed runtimes including unregistered QEMU
	events, err := svc.Reconcile(ctx, []runtime.SandboxInstance{
		*instFC,
		*instPM,
		{ID: "q-1", Kind: runtime.KindQEMU},
	})
	if !errors.Is(err, runtime.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unregistered qemu, got %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 reconcile events, got %d", len(events))
	}
	if events[2].SandboxID != "q-1" || !events[2].State.Unknown || !errors.Is(events[2].Err, runtime.ErrNotFound) {
		t.Fatalf("unexpected qemu reconcile event: %+v", events[2])
	}

	// Verify hooks fired
	if len(transitions) < 6 {
		t.Fatalf("expected state transition hooks, got %v", transitions)
	}
	if len(errs) < 4 {
		t.Fatalf("expected error hooks for unsupported ops, got %v", errs)
	}
}

func TestPerSandboxConcurrentLocking(t *testing.T) {
	ctx := context.Background()
	fc := &fakeDriver{
		kind: runtime.KindFirecracker,
		caps: runtime.Capabilities{Kind: runtime.KindFirecracker, Available: true, SupportsSuspend: true},
	}

	sameInFlight := atomic.Int32{}
	maxSame := atomic.Int32{}
	fc.stopFn = func(_ context.Context, inst *runtime.SandboxInstance, _ time.Duration) error {
		if inst.ID == "same" {
			cur := sameInFlight.Add(1)
			for {
				prev := maxSame.Load()
				if cur <= prev || maxSame.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			sameInFlight.Add(-1)
		}
		return nil
	}

	svc := NewService(runtime.NewRegistry(fc))
	inst := &runtime.SandboxInstance{ID: "same", Kind: runtime.KindFirecracker}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := svc.Stop(ctx, inst, time.Second); err != nil {
				t.Errorf("Stop failed: %v", err)
			}
		}()
	}
	wg.Wait()

	if maxSame.Load() != 1 {
		t.Fatalf("expected per-sandbox mutex to limit concurrency to 1, saw %d", maxSame.Load())
	}

	svc.locksMu.Lock()
	remaining := len(svc.locks)
	svc.locksMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected idle lock entries to be cleaned up, %d remaining", remaining)
	}

	// Different sandboxes proceed concurrently
	bothEntered := make(chan struct{})
	var entered atomic.Int32
	fc.stopFn = func(_ context.Context, _ *runtime.SandboxInstance, _ time.Duration) error {
		if entered.Add(1) == 2 {
			close(bothEntered)
		}
		select {
		case <-bothEntered:
			return nil
		case <-time.After(time.Second):
			return errors.New("timed out waiting for parallel sandboxes")
		}
	}

	var pwg sync.WaitGroup
	for _, id := range []string{"a", "b"} {
		pwg.Add(1)
		go func(id string) {
			defer pwg.Done()
			if err := svc.Stop(ctx, &runtime.SandboxInstance{ID: id, Kind: runtime.KindFirecracker}, time.Second); err != nil {
				t.Errorf("parallel Stop(%s) failed: %v", id, err)
			}
		}(id)
	}
	pwg.Wait()
}

func TestErrorPropagation(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("driver failure")
	fc := &fakeDriver{
		kind: runtime.KindFirecracker,
		caps: runtime.Capabilities{Kind: runtime.KindFirecracker, Available: true, SupportsSuspend: true},
		startFn: func(context.Context, *runtime.PreparedSandbox, *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
			return runtime.RuntimeHandle{}, boom
		},
		execFn: func(context.Context, *runtime.SandboxInstance, runtime.ExecRequest) (runtime.ExecResult, error) {
			return runtime.ExecResult{ExitCode: 2}, boom
		},
	}
	svc := NewService(runtime.NewRegistry(fc))

	if _, err := svc.Prepare(ctx, runtime.SandboxSpec{}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec, got %v", err)
	}
	if _, err := svc.Start(ctx, &runtime.PreparedSandbox{ID: "x", Kind: runtime.KindFirecracker}, nil); !errors.Is(err, boom) {
		t.Fatalf("expected driver boom error, got %v", err)
	}
	res, err := svc.Exec(ctx, &runtime.SandboxInstance{ID: "x", Kind: runtime.KindFirecracker}, runtime.ExecRequest{Command: []string{"false"}})
	if !errors.Is(err, boom) || res.ExitCode != 2 {
		t.Fatalf("expected ExecResult{ExitCode:2}, boom; got %+v, %v", res, err)
	}
	if _, err := svc.Status(ctx, &runtime.SandboxInstance{ID: "x", Kind: runtime.KindQEMU}); !errors.Is(err, runtime.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unregistered kind, got %v", err)
	}
}
