package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
)

type stubRuntimeDriver struct {
	kind cruntime.Kind

	mu            sync.Mutex
	preparedSpecs []cruntime.SandboxSpec
	startedIDs    []string
	stoppedIDs    []string
	deletedIDs    []string
	suspendedIDs  []string
	resumedIDs    []string
	execReqs      []cruntime.ExecRequest
	execFn        func(req cruntime.ExecRequest) (cruntime.ExecResult, error)
}

func (d *stubRuntimeDriver) Kind() cruntime.Kind { return d.kind }

func (d *stubRuntimeDriver) Probe(context.Context) cruntime.Capabilities {
	return cruntime.Capabilities{
		Kind:               d.kind,
		Available:          true,
		Version:            "test-1.0",
		SupportsSuspend:    d.kind == cruntime.KindQEMU,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
	}
}

func (d *stubRuntimeDriver) Prepare(_ context.Context, spec cruntime.SandboxSpec) (*cruntime.PreparedSandbox, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.preparedSpecs = append(d.preparedSpecs, spec)
	dir := spec.RootDir
	if dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	prep := &cruntime.PreparedSandbox{
		ID:       spec.ID,
		Kind:     d.kind,
		Dir:      dir,
		Metadata: map[string]string{},
	}
	if d.kind == cruntime.KindQEMU {
		prep.RootfsPath = filepath.Join(dir, "disk.qcow2")
		_ = os.WriteFile(prep.RootfsPath, []byte("QFI\xfbstub"), 0o600)
		prep.SocketPath = filepath.Join(dir, "qmp.sock")
		prep.ConfigPath = filepath.Join(dir, "cidata.iso")
		prep.VsockCID = 42
		prep.Metadata["serial_sock"] = filepath.Join(dir, "serial.sock")
		prep.Metadata["base_rootfs"] = spec.RootfsPath
	}
	return prep, nil
}

func (d *stubRuntimeDriver) Start(_ context.Context, prep *cruntime.PreparedSandbox, _ *cruntime.NetAttachment) (cruntime.RuntimeHandle, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startedIDs = append(d.startedIDs, prep.ID)
	h := cruntime.RuntimeHandle{
		PID:       4242,
		RuntimeID: string(d.kind) + "-" + prep.ID,
	}
	if d.kind == cruntime.KindQEMU {
		h.SocketPath = prep.SocketPath
		h.ConsolePath = prep.Metadata["serial_sock"]
		h.VsockCID = prep.VsockCID
	} else if d.kind == cruntime.KindPodman {
		h.ConsolePath = "compute-sbx-" + prep.ID
	}
	return h, nil
}

func (d *stubRuntimeDriver) Stop(_ context.Context, inst *cruntime.SandboxInstance, _ time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stoppedIDs = append(d.stoppedIDs, inst.ID)
	return nil
}

func (d *stubRuntimeDriver) Delete(_ context.Context, inst *cruntime.SandboxInstance) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deletedIDs = append(d.deletedIDs, inst.ID)
	return nil
}

func (d *stubRuntimeDriver) Status(_ context.Context, _ *cruntime.SandboxInstance) (cruntime.RuntimeState, error) {
	return cruntime.NewRuntimeState(cruntime.StateRunning, 4242, "running"), nil
}

func (d *stubRuntimeDriver) Reconcile(_ context.Context, _ []cruntime.SandboxInstance) ([]cruntime.ReconcileEvent, error) {
	return nil, nil
}

func (d *stubRuntimeDriver) Exec(_ context.Context, _ *cruntime.SandboxInstance, req cruntime.ExecRequest) (cruntime.ExecResult, error) {
	d.mu.Lock()
	d.execReqs = append(d.execReqs, req)
	fn := d.execFn
	d.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return cruntime.ExecResult{ExitCode: 0, Stdout: []byte("ok\n")}, nil
}

func (d *stubRuntimeDriver) OpenConsole(_ context.Context, _ *cruntime.SandboxInstance, _ cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
	return nil, cruntime.ErrUnsupported
}

func (d *stubRuntimeDriver) ExportTemplate(_ context.Context, _ *cruntime.SandboxInstance, _ cruntime.ExportDest) (cruntime.ExportResult, error) {
	return cruntime.ExportResult{}, cruntime.ErrUnsupported
}

func (d *stubRuntimeDriver) Suspend(_ context.Context, inst *cruntime.SandboxInstance, _ cruntime.SuspendDest) (cruntime.SuspendResult, error) {
	if d.kind != cruntime.KindQEMU {
		return cruntime.SuspendResult{}, cruntime.ErrUnsupported
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.suspendedIDs = append(d.suspendedIDs, inst.ID)
	return cruntime.SuspendResult{}, nil
}

func (d *stubRuntimeDriver) Resume(_ context.Context, spec cruntime.SandboxSpec, _ cruntime.SuspendDest, _ *cruntime.NetAttachment) (cruntime.RuntimeHandle, error) {
	if d.kind != cruntime.KindQEMU {
		return cruntime.RuntimeHandle{}, cruntime.ErrUnsupported
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resumedIDs = append(d.resumedIDs, spec.ID)
	return cruntime.RuntimeHandle{
		PID:         4242,
		RuntimeID:   "qemu-" + spec.ID,
		SocketPath:  spec.Metadata["qmp_sock"],
		ConsolePath: spec.Metadata["serial_sock"],
		VsockCID:    42,
	}, nil
}

func newMultiRuntimeTestServer(t *testing.T, podmanDrv, qemuDrv *stubRuntimeDriver) (*Server, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "db", "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	policy := db.DefaultSchedulingPolicy()
	policy.HostReservedDiskMB = 0
	if err := store.SaveSchedulingPolicy(context.Background(), policy); err != nil {
		t.Fatal(err)
	}

	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imagesDir, "rootfs.ext4"), []byte("fc rootfs"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create a dummy QCOW2 cloud image for QEMU tests.
	if err := os.WriteFile(filepath.Join(imagesDir, "ubuntu-24.04-cloudimg.qcow2"), []byte("QFI\xfbplaceholder"), 0o600); err != nil {
		t.Fatal(err)
	}

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "rootfs.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{
		BridgeName: "testbr0",
		SubnetCIDR: "192.168.55.0/24",
		GatewayIP:  "192.168.55.1",
	}, testRunner{})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Images.ImagesDir = imagesDir
	cfg.Images.VMsDir = filepath.Join(root, "vms")
	cfg.Defaults.DiskSizeMB = 1024
	withTestHostCapacity(&cfg)

	vmMgr := vm.NewManager(vm.Config{Defaults: cfg.Defaults, Resources: cfg.Resources}, store, netMgr, storMgr)
	srv := NewServer(vmMgr, cfg)
	srv.sandboxSvc = sandbox.NewService(cruntime.NewRegistry(podmanDrv, qemuDrv))

	// Advertise all three runtimes on nod_host_local so scheduler places them locally.
	capsRaw, _ := json.Marshal(map[string]any{
		"protocol_version": 2,
		"runtimes": map[string]api.RuntimeCapability{
			"firecracker": {Kind: "firecracker", Available: true},
			"podman":      {Kind: "podman", Available: true},
			"qemu":        {Kind: "qemu", Available: true},
		},
	})
	if local, err := store.GetWorkerNode(context.Background(), "nod_host_local"); err == nil && local != nil {
		local.CapabilitiesJSON = string(capsRaw)
		_ = store.SaveWorkerNode(context.Background(), local)
	}

	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, ts, imagesDir
}

func TestLocalMultiRuntimeRouting_PodmanAndQEMU(t *testing.T) {
	podmanDrv := &stubRuntimeDriver{kind: cruntime.KindPodman}
	qemuDrv := &stubRuntimeDriver{kind: cruntime.KindQEMU}
	_, ts, _ := newMultiRuntimeTestServer(t, podmanDrv, qemuDrv)

	// 1. Create + auto-start Podman sandbox with advertised default image "ubuntu:24.04"
	createPodmanBody := `{"name":"phys-podman","runtime":"podman","image":"ubuntu:24.04","auto_start":true}`
	resp, err := http.Post(ts.URL+"/api/v1/sandboxes", "application/json", strings.NewReader(createPodmanBody))
	if err != nil {
		t.Fatalf("POST podman sandbox: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 201 for podman sandbox with ubuntu:24.04, got %d: %s", resp.StatusCode, string(b))
	}
	var podVM db.VM
	if err := json.NewDecoder(resp.Body).Decode(&podVM); err != nil {
		t.Fatalf("decode podman VM: %v", err)
	}
	if podVM.Runtime != "podman" || podVM.Status != db.StatusRunning {
		t.Fatalf("unexpected podman VM state: runtime=%q status=%q", podVM.Runtime, podVM.Status)
	}
	if strings.Contains(podVM.SocketPath, "firecracker") || strings.Contains(podVM.KernelPath, "vmlinux") || strings.HasSuffix(podVM.RootfsPath, ".ext4") {
		t.Fatalf("podman sandbox leaked Firecracker artifacts: socket=%q kernel=%q rootfs=%q", podVM.SocketPath, podVM.KernelPath, podVM.RootfsPath)
	}
	if podVM.RootfsPath != "ubuntu:24.04" {
		t.Fatalf("expected podman rootfs_path=ubuntu:24.04, got %q", podVM.RootfsPath)
	}
	if len(podmanDrv.preparedSpecs) != 1 || len(podmanDrv.startedIDs) != 1 {
		t.Fatalf("expected podman driver Prepare/Start called once, got prepare=%d start=%d", len(podmanDrv.preparedSpecs), len(podmanDrv.startedIDs))
	}

	// 2. Exec inside Podman sandbox (no user specified -> stays container default, not forced to 'compute')
	execResp, err := http.Post(ts.URL+"/api/v1/sandboxes/"+podVM.ID+"/exec", "application/json", strings.NewReader(`{"command":"whoami"}`))
	if err != nil {
		t.Fatalf("POST podman exec: %v", err)
	}
	execResp.Body.Close()
	if execResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for podman exec, got %d", execResp.StatusCode)
	}
	if len(podmanDrv.execReqs) == 0 {
		t.Fatalf("expected podman exec request to be recorded")
	}
	lastExec := podmanDrv.execReqs[len(podmanDrv.execReqs)-1]
	if lastExec.User != "" || !strings.Contains(strings.Join(lastExec.Command, " "), "whoami") {
		t.Fatalf("expected podman whoami exec to preserve empty default user, got %+v", lastExec)
	}

	// 3. Process kill normalizes SIGTERM -> TERM and rejects invalid signals
	podmanDrv.execFn = func(req cruntime.ExecRequest) (cruntime.ExecResult, error) {
		cmdLine := strings.Join(req.Command, " ")
		if strings.Contains(cmdLine, "kill -s SIGTERM") {
			return cruntime.ExecResult{ExitCode: 1, Stderr: []byte("sh: 1: kill: invalid signal number or name: SIGTERM")}, nil
		}
		return cruntime.ExecResult{ExitCode: 0}, nil
	}
	killResp, err := http.Post(ts.URL+"/api/v1/sandboxes/"+podVM.ID+"/processes/kill", "application/json", strings.NewReader(`{"pid":123,"signal":"SIGTERM"}`))
	if err != nil {
		t.Fatalf("POST kill SIGTERM: %v", err)
	}
	killBody, _ := io.ReadAll(killResp.Body)
	killResp.Body.Close()
	if killResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for SIGTERM kill, got %d: %s", killResp.StatusCode, string(killBody))
	}
	badKillResp, err := http.Post(ts.URL+"/api/v1/sandboxes/"+podVM.ID+"/processes/kill", "application/json", strings.NewReader(`{"pid":123,"signal":"TERM;id"}`))
	if err != nil {
		t.Fatalf("POST kill invalid signal: %v", err)
	}
	badKillResp.Body.Close()
	if badKillResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid signal, got %d", badKillResp.StatusCode)
	}
	podmanDrv.execFn = nil

	// 4. Stop and Delete Podman sandbox via driver
	stopResp, err := http.Post(ts.URL+"/api/v1/sandboxes/"+podVM.ID+"/stop", "application/json", nil)
	if err != nil {
		t.Fatalf("POST podman stop: %v", err)
	}
	stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusOK || len(podmanDrv.stoppedIDs) != 1 {
		t.Fatalf("expected podman driver Stop called once, status=%d stopped=%d", stopResp.StatusCode, len(podmanDrv.stoppedIDs))
	}
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/sandboxes/"+podVM.ID, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE podman: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK || len(podmanDrv.deletedIDs) != 1 {
		t.Fatalf("expected podman driver Delete called once, status=%d deleted=%d", delResp.StatusCode, len(podmanDrv.deletedIDs))
	}

	// 5. Create + auto-start QEMU sandbox with default cloud image
	createQEMUBody := `{"name":"phys-qemu","runtime":"qemu","auto_start":true}`
	qResp, err := http.Post(ts.URL+"/api/v1/sandboxes", "application/json", strings.NewReader(createQEMUBody))
	if err != nil {
		t.Fatalf("POST qemu sandbox: %v", err)
	}
	defer qResp.Body.Close()
	if qResp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(qResp.Body)
		t.Fatalf("expected 201 for qemu sandbox, got %d: %s", qResp.StatusCode, string(b))
	}
	var qemuVM db.VM
	if err := json.NewDecoder(qResp.Body).Decode(&qemuVM); err != nil {
		t.Fatalf("decode qemu VM: %v", err)
	}
	if qemuVM.Runtime != "qemu" || qemuVM.Status != db.StatusRunning {
		t.Fatalf("unexpected qemu VM state: runtime=%q status=%q", qemuVM.Runtime, qemuVM.Status)
	}
	if !strings.HasSuffix(qemuVM.SocketPath, "qmp.sock") || !strings.HasSuffix(qemuVM.RootfsPath, "disk.qcow2") {
		t.Fatalf("expected QEMU qmp.sock and disk.qcow2, got socket=%q rootfs=%q", qemuVM.SocketPath, qemuVM.RootfsPath)
	}
	if len(qemuDrv.preparedSpecs) != 1 || len(qemuDrv.startedIDs) != 1 {
		t.Fatalf("expected qemu driver Prepare/Start called once, got prepare=%d start=%d", len(qemuDrv.preparedSpecs), len(qemuDrv.startedIDs))
	}

	// 6. REST /exec on QEMU without "user" defaults to "compute", explicit "root" is preserved
	qExec1, _ := http.Post(ts.URL+"/api/v1/sandboxes/"+qemuVM.ID+"/exec", "application/json", strings.NewReader(`{"command":"whoami"}`))
	qExec1.Body.Close()
	qExec2, _ := http.Post(ts.URL+"/api/v1/sandboxes/"+qemuVM.ID+"/exec", "application/json", strings.NewReader(`{"command":"whoami","user":"root"}`))
	qExec2.Body.Close()
	if len(qemuDrv.execReqs) != 2 || qemuDrv.execReqs[0].User != "compute" || qemuDrv.execReqs[1].User != "root" {
		t.Fatalf("unexpected QEMU exec users: %+v", qemuDrv.execReqs)
	}

	// 7. Firecracker still rejects OCI image "ubuntu:24.04"
	fcBad, err := http.Post(ts.URL+"/api/v1/sandboxes", "application/json", strings.NewReader(`{"name":"fc-bad-img","runtime":"firecracker","image":"ubuntu:24.04"}`))
	if err != nil {
		t.Fatalf("POST fc bad image: %v", err)
	}
	fcBad.Body.Close()
	if fcBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for firecracker with ubuntu:24.04, got %d", fcBad.StatusCode)
	}
}

func TestNormalizeKillSignal(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "TERM", false},
		{"SIGTERM", "TERM", false},
		{"sigterm", "TERM", false},
		{"TERM", "TERM", false},
		{"SIGKILL", "KILL", false},
		{"9", "9", false},
		{"15", "15", false},
		{"0", "", true},
		{"99", "", true},
		{"TERM; rm -rf /", "", true},
		{"BOGUS", "", true},
	}
	for _, tc := range tests {
		got, err := vm.NormalizeKillSignal(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeKillSignal(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("NormalizeKillSignal(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestResolveLocalQEMUImagePath_ISOValidation(t *testing.T) {
	dir := t.TempDir()
	isoFile := filepath.Join(dir, "boot.iso")
	if err := os.WriteFile(isoFile, []byte("iso"), 0o600); err != nil {
		t.Fatalf("write iso: %v", err)
	}

	srv := &Server{}
	srv.cfg.Images.ImagesDir = dir

	// Missing ISO must fail with HTTP 400.
	_, err := srv.resolveQEMUImagePath(context.Background(), vm.CreateRequest{
		RuntimeConfig: map[string]interface{}{"iso_path": filepath.Join(dir, "missing.iso")},
	}, "ubuntu-24.04-cloudimg")
	if err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("expected not accessible error for missing iso_path, got %v", err)
	}

	// Directory ISO must fail.
	_, err = srv.resolveQEMUImagePath(context.Background(), vm.CreateRequest{
		RuntimeConfig: map[string]interface{}{"iso_path": dir},
	}, "ubuntu-24.04-cloudimg")
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("expected directory error for iso_path, got %v", err)
	}

	// Existing ISO succeeds for ISO-only boot.
	p, err := srv.resolveQEMUImagePath(context.Background(), vm.CreateRequest{
		RuntimeConfig: map[string]interface{}{"iso_path": isoFile},
	}, "ubuntu-24.04-cloudimg")
	if err != nil || p != "" {
		t.Fatalf("expected empty path and nil error for valid iso_path, got path=%q err=%v", p, err)
	}
}

func TestLocalQEMUCloneAndPauseResume(t *testing.T) {
	podmanDrv := &stubRuntimeDriver{kind: cruntime.KindPodman}
	qemuDrv := &stubRuntimeDriver{kind: cruntime.KindQEMU}
	_, ts, _ := newMultiRuntimeTestServer(t, podmanDrv, qemuDrv)

	// 1. Create and auto-start a QEMU sandbox.
	resp, err := http.Post(ts.URL+"/api/v1/sandboxes", "application/json", strings.NewReader(`{
		"name": "qemu-src",
		"runtime": "qemu",
		"image": "ubuntu-24.04-cloudimg",
		"vcpus": 2,
		"memory_mb": 2048,
		"disk_mb": 4096,
		"auto_start": true
	}`))
	if err != nil {
		t.Fatalf("POST qemu create: %v", err)
	}
	var srcVM db.VM
	if err := json.NewDecoder(resp.Body).Decode(&srcVM); err != nil {
		t.Fatalf("decode srcVM: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating qemu-src, got %d", resp.StatusCode)
	}
	if srcVM.Runtime != "qemu" || srcVM.Status != db.StatusRunning {
		t.Fatalf("expected running qemu sandbox, got runtime=%q status=%q", srcVM.Runtime, srcVM.Status)
	}

	// 2. Clone/replicate the QEMU sandbox with auto_start=true.
	cloneResp, err := http.Post(ts.URL+"/api/v1/vms/"+srcVM.ID+"/clone", "application/json", strings.NewReader(`{
		"name": "qemu-clone",
		"auto_start": true
	}`))
	if err != nil {
		t.Fatalf("POST qemu clone: %v", err)
	}
	var clonedVM db.VM
	if err := json.NewDecoder(cloneResp.Body).Decode(&clonedVM); err != nil {
		t.Fatalf("decode clonedVM: %v", err)
	}
	cloneResp.Body.Close()
	if cloneResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 cloning qemu-src, got %d", cloneResp.StatusCode)
	}
	if clonedVM.Runtime != "qemu" {
		t.Fatalf("expected cloned sandbox runtime=qemu, got %q", clonedVM.Runtime)
	}
	if clonedVM.Status != db.StatusRunning {
		t.Fatalf("expected cloned QEMU sandbox status=running, got %q", clonedVM.Status)
	}
	if len(qemuDrv.preparedSpecs) != 2 {
		t.Fatalf("expected 2 QEMU Prepare calls (src + clone), got %d", len(qemuDrv.preparedSpecs))
	}
	if qemuDrv.preparedSpecs[1].Metadata["clone_from_disk"] != srcVM.DiskPath {
		t.Fatalf("expected clone_from_disk=%q, got %q", srcVM.DiskPath, qemuDrv.preparedSpecs[1].Metadata["clone_from_disk"])
	}
	if len(qemuDrv.startedIDs) != 2 {
		t.Fatalf("expected 2 QEMU Start calls (src + clone), got %d", len(qemuDrv.startedIDs))
	}

	// 3. Pause the cloned QEMU sandbox via /pause.
	pauseResp, err := http.Post(ts.URL+"/api/v1/vms/"+clonedVM.ID+"/pause", "application/json", nil)
	if err != nil {
		t.Fatalf("POST qemu pause: %v", err)
	}
	var pausedVM db.VM
	if err := json.NewDecoder(pauseResp.Body).Decode(&pausedVM); err != nil {
		t.Fatalf("decode pausedVM: %v", err)
	}
	pauseResp.Body.Close()
	if pauseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 pausing qemu-clone, got %d", pauseResp.StatusCode)
	}
	if pausedVM.Status != db.StatusPaused {
		t.Fatalf("expected status=paused after /pause, got %q", pausedVM.Status)
	}
	if len(qemuDrv.suspendedIDs) != 1 || qemuDrv.suspendedIDs[0] != clonedVM.InternalID {
		t.Fatalf("expected QEMU Suspend for %q, got %v", clonedVM.InternalID, qemuDrv.suspendedIDs)
	}

	// 4. Resume the paused QEMU sandbox via /resume.
	resumeResp, err := http.Post(ts.URL+"/api/v1/vms/"+clonedVM.ID+"/resume", "application/json", nil)
	if err != nil {
		t.Fatalf("POST qemu resume: %v", err)
	}
	var resumedVM db.VM
	if err := json.NewDecoder(resumeResp.Body).Decode(&resumedVM); err != nil {
		t.Fatalf("decode resumedVM: %v", err)
	}
	resumeResp.Body.Close()
	if resumeResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 resuming qemu-clone, got %d", resumeResp.StatusCode)
	}
	if resumedVM.Status != db.StatusRunning {
		t.Fatalf("expected status=running after /resume, got %q", resumedVM.Status)
	}
	if len(qemuDrv.resumedIDs) != 1 || qemuDrv.resumedIDs[0] != clonedVM.InternalID {
		t.Fatalf("expected QEMU Resume for %q, got %v", clonedVM.InternalID, qemuDrv.resumedIDs)
	}
}
