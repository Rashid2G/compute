package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	podmanruntime "github.com/Rashid2G/compute/internal/runtime/podman"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
)

type stubWorkerRuntimeDriver struct {
	kind cruntime.Kind

	mu            sync.Mutex
	preparedSpecs []cruntime.SandboxSpec
	startedIDs    []string
	stoppedIDs    []string
	deletedIDs    []string
	execReqs      []cruntime.ExecRequest
	execFn        func(req cruntime.ExecRequest) (cruntime.ExecResult, error)
}

func (d *stubWorkerRuntimeDriver) Kind() cruntime.Kind { return d.kind }

func (d *stubWorkerRuntimeDriver) Probe(context.Context) cruntime.Capabilities {
	return cruntime.Capabilities{
		Kind:               d.kind,
		Available:          true,
		Version:            "test-1.0",
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
	}
}

func (d *stubWorkerRuntimeDriver) Prepare(_ context.Context, spec cruntime.SandboxSpec) (*cruntime.PreparedSandbox, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.preparedSpecs = append(d.preparedSpecs, spec)
	if spec.RootDir != "" {
		_ = os.MkdirAll(spec.RootDir, 0o755)
	}
	return &cruntime.PreparedSandbox{
		ID:       spec.ID,
		Kind:     d.kind,
		Dir:      spec.RootDir,
		Metadata: map[string]string{},
	}, nil
}

func (d *stubWorkerRuntimeDriver) Start(_ context.Context, prep *cruntime.PreparedSandbox, _ *cruntime.NetAttachment) (cruntime.RuntimeHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startedIDs = append(d.startedIDs, prep.ID)
	return cruntime.RuntimeHandle{
		PID:         9001,
		RuntimeID:   "compute-sbx-" + prep.ID,
		ConsolePath: "compute-sbx-" + prep.ID,
	}, nil
}

func (d *stubWorkerRuntimeDriver) Stop(_ context.Context, inst *cruntime.SandboxInstance, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stoppedIDs = append(d.stoppedIDs, inst.ID)
	return nil
}

func (d *stubWorkerRuntimeDriver) Delete(_ context.Context, inst *cruntime.SandboxInstance) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deletedIDs = append(d.deletedIDs, inst.ID)
	return nil
}

func (d *stubWorkerRuntimeDriver) Status(_ context.Context, _ *cruntime.SandboxInstance) (cruntime.RuntimeState, error) {
	return cruntime.NewRuntimeState(cruntime.StateRunning, 9001, "running"), nil
}

func (d *stubWorkerRuntimeDriver) Exec(_ context.Context, _ *cruntime.SandboxInstance, req cruntime.ExecRequest) (cruntime.ExecResult, error) {
	d.mu.Lock()
	d.execReqs = append(d.execReqs, req)
	fn := d.execFn
	d.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return cruntime.ExecResult{Stdout: []byte("ok\n"), ExitCode: 0}, nil
}

func (d *stubWorkerRuntimeDriver) OpenConsole(context.Context, *cruntime.SandboxInstance, cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
	return nil, cruntime.ErrUnsupported
}

func (d *stubWorkerRuntimeDriver) ExportTemplate(context.Context, *cruntime.SandboxInstance, cruntime.ExportDest) (cruntime.ExportResult, error) {
	return cruntime.ExportResult{}, cruntime.ErrUnsupported
}

func (d *stubWorkerRuntimeDriver) Suspend(context.Context, *cruntime.SandboxInstance, cruntime.SuspendDest) (cruntime.SuspendResult, error) {
	return cruntime.SuspendResult{}, cruntime.ErrUnsupported
}

func (d *stubWorkerRuntimeDriver) Resume(context.Context, cruntime.SandboxSpec, cruntime.SuspendDest, *cruntime.NetAttachment) (cruntime.RuntimeHandle, error) {
	return cruntime.RuntimeHandle{}, cruntime.ErrUnsupported
}

func (d *stubWorkerRuntimeDriver) Reconcile(context.Context, []cruntime.SandboxInstance) ([]cruntime.ReconcileEvent, error) {
	return nil, nil
}

func newTestWorkerWithSandboxService(t *testing.T, drivers ...cruntime.Driver) (*Client, *db.Store) {
	t.Helper()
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
	vmMgr := vm.NewManager(vm.Config{
		ManagedByControlPlane: true,
		Defaults: config.DefaultsConfig{
			VCPUs:      1,
			MemoryMB:   512,
			DiskSizeMB: 4096,
			Image:      "ubuntu-24",
		},
	}, store, nil, storMgr)

	sup := NewMicroVMSupervisor(vmMgr, 5*time.Second)
	var svc *sandbox.Service
	if len(drivers) > 0 {
		svc = sandbox.NewService(cruntime.NewRegistry(drivers...))
		sup.SetSandboxService(svc)
	}
	client := &Client{
		Config: Config{
			StateDir:  tmp,
			ImagesDir: imagesDir,
			VMsDir:    vmsDir,
		},
		Supervisor:     sup,
		VMManager:      vmMgr,
		SandboxService: svc,
	}
	return client, store
}

func mustMarshalPayload(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return b
}

func TestWorkerRPCPodmanLifecycle(t *testing.T) {
	podmanDrv := &stubWorkerRuntimeDriver{kind: cruntime.KindPodman}
	podmanDrv.execFn = func(req cruntime.ExecRequest) (cruntime.ExecResult, error) {
		cmd := strings.Join(req.Command, " ")
		switch {
		case strings.Contains(cmd, "base64 "):
			return cruntime.ExecResult{Stdout: []byte(base64.StdEncoding.EncodeToString([]byte("hello world"))), ExitCode: 0}, nil
		case strings.Contains(cmd, "ps -eo"):
			return cruntime.ExecResult{Stdout: []byte("123 1 root 0.1 0.2 S sleep sleep 60\n"), ExitCode: 0}, nil
		case strings.Contains(cmd, "nohup "):
			return cruntime.ExecResult{Stdout: []byte("456\n"), ExitCode: 0}, nil
		default:
			return cruntime.ExecResult{Stdout: []byte("podman-ok\n"), ExitCode: 0}, nil
		}
	}

	client, store := newTestWorkerWithSandboxService(t, podmanDrv)
	ctx := context.Background()

	// 1. vm.create with podman + alpine:latest + auto_start
	createRes, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-create",
		Method:    "vm.create",
		Payload: mustMarshalPayload(t, api.WorkerVMCreateRequest{
			Name:      "podman-e2e",
			OwnerID:   "usr_test",
			Runtime:   "podman",
			Image:     "alpine:latest",
			AutoStart: true,
		}),
	})
	if err != nil {
		t.Fatalf("vm.create podman failed: %v", err)
	}
	created, ok := createRes.(*db.VM)
	if !ok {
		t.Fatalf("expected *db.VM, got %T", createRes)
	}
	if created.Runtime != "podman" {
		t.Fatalf("expected runtime podman, got %q", created.Runtime)
	}
	if created.Status != db.StatusRunning {
		t.Fatalf("expected status running, got %s", created.Status)
	}
	if created.RootfsPath != "alpine:latest" {
		t.Fatalf("expected image alpine:latest, got %q", created.RootfsPath)
	}
	if len(podmanDrv.preparedSpecs) != 1 || len(podmanDrv.startedIDs) != 1 {
		t.Fatalf("expected 1 prepare and 1 start, got %d and %d", len(podmanDrv.preparedSpecs), len(podmanDrv.startedIDs))
	}

	// 2. vm.exec
	execRes, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-exec",
		Method:    "vm.exec",
		Payload: mustMarshalPayload(t, api.WorkerVMExecRequest{
			VMID:    created.ID,
			Command: "echo hi",
		}),
	})
	if err != nil {
		t.Fatalf("vm.exec podman failed: %v", err)
	}
	er := execRes.(*vm.ExecResponse)
	if er.ExitCode != 0 || strings.TrimSpace(er.Stdout) != "podman-ok" {
		t.Fatalf("unexpected exec response: %+v", er)
	}

	// 3. vm.files (write + read)
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-write",
		Method:    "vm.files",
		Payload: mustMarshalPayload(t, api.WorkerVMFilesRequest{
			VMID:    created.ID,
			Action:  "write",
			Path:    "/tmp/test.txt",
			Content: "hello world",
		}),
	}); err != nil {
		t.Fatalf("vm.files write failed: %v", err)
	}
	readRes, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-read",
		Method:    "vm.files",
		Payload: mustMarshalPayload(t, api.WorkerVMFilesRequest{
			VMID:   created.ID,
			Action: "read",
			Path:   "/tmp/test.txt",
		}),
	})
	if err != nil {
		t.Fatalf("vm.files read failed: %v", err)
	}
	if rm := readRes.(map[string]interface{}); rm["content"] != "hello world" {
		t.Fatalf("unexpected read content: %+v", rm)
	}

	// 4. vm.processes (list + start + kill)
	psRes, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-ps",
		Method:    "vm.processes",
		Payload: mustMarshalPayload(t, api.WorkerVMProcessesRequest{
			VMID:   created.ID,
			Action: "list",
		}),
	})
	if err != nil {
		t.Fatalf("vm.processes list failed: %v", err)
	}
	if pm := psRes.(map[string]interface{}); pm["processes"] == nil {
		t.Fatalf("expected processes list, got %+v", pm)
	}
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-ps-start",
		Method:    "vm.processes",
		Payload: mustMarshalPayload(t, api.WorkerVMProcessesRequest{
			VMID:    created.ID,
			Action:  "start",
			Command: "sleep 60",
		}),
	}); err != nil {
		t.Fatalf("vm.processes start failed: %v", err)
	}
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-ps-kill",
		Method:    "vm.processes",
		Payload: mustMarshalPayload(t, api.WorkerVMProcessesRequest{
			VMID:   created.ID,
			Action: "kill",
			PID:    456,
		}),
	}); err != nil {
		t.Fatalf("vm.processes kill failed: %v", err)
	}

	// 5. vm.ssh_sync and vm.ensure_sshd skip cleanly
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-ssh",
		Method:    "vm.ssh_sync",
		Payload: mustMarshalPayload(t, api.WorkerVMSSHSyncRequest{
			VMID:       created.ID,
			PublicKeys: []string{"ssh-ed25519 AAAA test"},
		}),
	}); err != nil {
		t.Fatalf("vm.ssh_sync should skip cleanly: %v", err)
	}
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-sshd",
		Method:    "vm.ensure_sshd",
		Payload:   mustMarshalPayload(t, api.WorkerVMIDRequest{VMID: created.ID}),
	}); err != nil {
		t.Fatalf("vm.ensure_sshd should skip cleanly: %v", err)
	}

	// 6. vm.save_state and vm.resume return ErrUnsupported
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-save",
		Method:    "vm.save_state",
		Payload:   mustMarshalPayload(t, api.WorkerVMIDRequest{VMID: created.ID}),
	}); !errors.Is(err, cruntime.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for vm.save_state, got %v", err)
	}
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-resume",
		Method:    "vm.resume",
		Payload:   mustMarshalPayload(t, api.WorkerVMIDRequest{VMID: created.ID}),
	}); !errors.Is(err, cruntime.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for vm.resume, got %v", err)
	}

	// 7. vm.stop + vm.start
	stopRes, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-stop",
		Method:    "vm.stop",
		Payload:   mustMarshalPayload(t, api.WorkerVMIDRequest{VMID: created.ID}),
	})
	if err != nil {
		t.Fatalf("vm.stop failed: %v", err)
	}
	if stopRes.(*db.VM).Status != db.StatusStopped {
		t.Fatalf("expected stopped status, got %s", stopRes.(*db.VM).Status)
	}
	startRes, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-start",
		Method:    "vm.start",
		Payload:   mustMarshalPayload(t, api.WorkerVMIDRequest{VMID: created.ID}),
	})
	if err != nil {
		t.Fatalf("vm.start failed: %v", err)
	}
	if startRes.(*db.VM).Status != db.StatusRunning {
		t.Fatalf("expected running status, got %s", startRes.(*db.VM).Status)
	}

	// 8. vm.delete
	if _, err := client.dispatchRPC(ctx, api.WorkerRPCRequest{
		RequestID: "req-delete",
		Method:    "vm.delete",
		Payload:   mustMarshalPayload(t, api.WorkerVMIDRequest{VMID: created.ID}),
	}); err != nil {
		t.Fatalf("vm.delete failed: %v", err)
	}
	if len(podmanDrv.deletedIDs) != 1 {
		t.Fatalf("expected 1 delete call, got %d", len(podmanDrv.deletedIDs))
	}
	if got, _ := store.GetVM(ctx, created.ID); got != nil {
		t.Fatalf("expected vm record deleted from worker store, got %+v", got)
	}
}

func TestWorkerRPCPodmanWithoutSandboxService(t *testing.T) {
	client, _ := newTestWorkerWithSandboxService(t)
	_, err := client.dispatchRPC(context.Background(), api.WorkerRPCRequest{
		RequestID: "req-create-nosvc",
		Method:    "vm.create",
		Payload: mustMarshalPayload(t, api.WorkerVMCreateRequest{
			Name:    "podman-nosvc",
			OwnerID: "usr_test",
			Runtime: "podman",
			Image:   "alpine:latest",
		}),
	})
	if err == nil || !strings.Contains(err.Error(), "sandbox service is not initialized") {
		t.Fatalf("expected sandbox service not initialized error, got %v", err)
	}
}

type togglePodmanRunner struct {
	mu        sync.Mutex
	installed bool
}

func (r *togglePodmanRunner) Run(_ context.Context, spec podmanruntime.CommandSpec) (podmanruntime.CommandResult, error) {
	r.mu.Lock()
	ok := r.installed
	r.mu.Unlock()
	if !ok {
		return podmanruntime.CommandResult{ExitCode: 127, Stderr: []byte("exec: \"podman\": executable file not found in $PATH")}, errors.New("not found")
	}
	if len(spec.Args) > 0 && spec.Args[0] == "--version" {
		return podmanruntime.CommandResult{Stdout: []byte("podman version 5.0.0\n")}, nil
	}
	if len(spec.Args) > 0 && spec.Args[0] == "info" {
		return podmanruntime.CommandResult{Stdout: []byte(`{"host":{"security":{"rootless":false},"cgroupManager":"systemd"},"store":{"graphRoot":"/var/lib/containers/storage"}}`)}, nil
	}
	return podmanruntime.CommandResult{Stdout: []byte("ok\n")}, nil
}

func (r *togglePodmanRunner) StartInteractive(context.Context, podmanruntime.CommandSpec) (io.ReadWriteCloser, error) {
	return nil, cruntime.ErrUnsupported
}

func TestPodmanDriverDynamicAvailabilityWithoutRestart(t *testing.T) {
	runner := &togglePodmanRunner{installed: false}
	drv := podmanruntime.New(podmanruntime.Config{
		PodmanBin: "podman",
		Runner:    runner,
		GetEUID:   func() int { return 0 },
	})
	svc := sandbox.NewService(cruntime.NewRegistry(drv))

	ctx := context.Background()
	capsBefore := svc.ProbeCapabilities(ctx)
	if capsBefore[cruntime.KindPodman].Available {
		t.Fatalf("expected podman unavailable before install")
	}

	// Simulate `compute node setup --runtimes podman` installing podman dynamically.
	runner.mu.Lock()
	runner.installed = true
	runner.mu.Unlock()

	capsAfter := svc.ProbeCapabilities(ctx)
	if !capsAfter[cruntime.KindPodman].Available {
		t.Fatalf("expected podman available after dynamic install without restart, reason=%s", capsAfter[cruntime.KindPodman].ReasonUnavailable)
	}
	if capsAfter[cruntime.KindPodman].Version != "podman version 5.0.0" {
		t.Fatalf("unexpected podman version: %q", capsAfter[cruntime.KindPodman].Version)
	}
}

func TestResolveWorkerQEMUImagePath_ISOValidationAndHint(t *testing.T) {
	dir := t.TempDir()
	isoFile := filepath.Join(dir, "boot.iso")
	if err := os.WriteFile(isoFile, []byte("iso"), 0o600); err != nil {
		t.Fatalf("write iso: %v", err)
	}

	client := &Client{Config: Config{ImagesDir: dir}}
	mgr := &vm.Manager{}

	// Missing ISO must fail instead of returning empty disk path.
	if _, err := client.resolveWorkerQEMUImagePath(context.Background(), mgr, vm.CreateRequest{
		RuntimeConfig: map[string]interface{}{"iso_path": filepath.Join(dir, "missing.iso")},
	}, "ubuntu-24.04-cloudimg"); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("expected not accessible error for missing iso_path, got %v", err)
	}

	// Directory passed as ISO must fail.
	if _, err := client.resolveWorkerQEMUImagePath(context.Background(), mgr, vm.CreateRequest{
		RuntimeConfig: map[string]interface{}{"iso_path": dir},
	}, "ubuntu-24.04-cloudimg"); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected directory error for iso_path, got %v", err)
	}

	// Valid existing ISO succeeds with empty rootfs path (ISO-only boot).
	if p, err := client.resolveWorkerQEMUImagePath(context.Background(), mgr, vm.CreateRequest{
		RuntimeConfig: map[string]interface{}{"iso_path": isoFile},
	}, "ubuntu-24.04-cloudimg"); err != nil || p != "" {
		t.Fatalf("expected empty path and nil error for valid iso_path, got path=%q err=%v", p, err)
	}

	// Missing cloud image error includes download hint and iso_path alternative.
	_, err := client.resolveWorkerQEMUImagePath(context.Background(), mgr, vm.CreateRequest{}, "ubuntu-24.04-cloudimg")
	if err == nil || !strings.Contains(err.Error(), "curl -fSL") || !strings.Contains(err.Error(), "iso_path") {
		t.Fatalf("expected actionable download hint for missing qemu image, got %v", err)
	}
}
