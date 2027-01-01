package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFirecrackerClientMock(t *testing.T) {
	// Unix socket path max length is 108 bytes on Linux, so use /tmp
	tmpDir, err := os.MkdirTemp("/tmp", "fc-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	sockPath := filepath.Join(tmpDir, "fc.sock")
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("failed to listen on unix sock: %v", err)
	}
	defer l.Close()

	calledEndpoints := make(map[string]bool)

	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calledEndpoints[r.Method+" "+r.URL.Path] = true

			switch r.URL.Path {
			case "/machine-config":
				var cfg MachineConfig
				json.NewDecoder(r.Body).Decode(&cfg)
				if cfg.VCPUCount != 2 || cfg.MemSizeMiB != 1024 {
					t.Errorf("unexpected machine config: %+v", cfg)
				}
				w.WriteHeader(http.StatusNoContent)
			case "/boot-source":
				var bs BootSource
				json.NewDecoder(r.Body).Decode(&bs)
				if bs.KernelImagePath != "/test/vmlinux" {
					t.Errorf("unexpected boot source: %+v", bs)
				}
				w.WriteHeader(http.StatusNoContent)
			case "/drives/rootfs":
				w.WriteHeader(http.StatusNoContent)
			case "/network-interfaces/eth0":
				w.WriteHeader(http.StatusNoContent)
			case "/actions":
				w.WriteHeader(http.StatusNoContent)
			case "/vm":
				w.WriteHeader(http.StatusNoContent)
			case "/snapshot/create":
				w.WriteHeader(http.StatusNoContent)
			case "/snapshot/load":
				w.WriteHeader(http.StatusNoContent)
			case "/vsock":
				var vsock VsockConfig
				json.NewDecoder(r.Body).Decode(&vsock)
				if vsock.GuestCID != 3 || vsock.UdsPath != "/test/vsock.sock" {
					t.Errorf("unexpected vsock config: %+v", vsock)
				}
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go server.Serve(l)
	defer server.Close()

	client := NewClient(sockPath)
	ctx := context.Background()

	if err := client.SetMachineConfig(ctx, MachineConfig{VCPUCount: 2, MemSizeMiB: 1024}); err != nil {
		t.Fatalf("SetMachineConfig failed: %v", err)
	}

	if err := client.SetBootSource(ctx, BootSource{KernelImagePath: "/test/vmlinux", BootArgs: "console=ttyS0"}); err != nil {
		t.Fatalf("SetBootSource failed: %v", err)
	}

	if err := client.AttachDrive(ctx, Drive{DriveID: "rootfs", PathOnHost: "/test/rootfs.ext4", IsRootDevice: true}); err != nil {
		t.Fatalf("AttachDrive failed: %v", err)
	}

	if err := client.AttachNetworkInterface(ctx, NetworkInterface{IfaceID: "eth0", GuestMAC: "06:00:ac:10:00:02", HostDevName: "tap0"}); err != nil {
		t.Fatalf("AttachNetworkInterface failed: %v", err)
	}

	if err := client.SetVsock(ctx, VsockConfig{VsockID: "vsock", GuestCID: 3, UdsPath: "/test/vsock.sock"}); err != nil {
		t.Fatalf("SetVsock failed: %v", err)
	}

	if err := client.StartInstance(ctx); err != nil {
		t.Fatalf("StartInstance failed: %v", err)
	}

	if err := client.Pause(ctx); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}

	if err := client.CreateSnapshot(ctx, "/test/snap", "/test/mem"); err != nil {
		t.Fatalf("CreateSnapshot failed: %v", err)
	}

	if err := client.LoadSnapshot(ctx, "/test/snap", "/test/mem", true); err != nil {
		t.Fatalf("LoadSnapshot failed: %v", err)
	}

	if err := client.Resume(ctx); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}

	if err := client.SendCtrlAltDel(ctx); err != nil {
		t.Fatalf("SendCtrlAltDel failed: %v", err)
	}

	expected := []string{
		"PUT /machine-config",
		"PUT /boot-source",
		"PUT /drives/rootfs",
		"PUT /network-interfaces/eth0",
		"PUT /vsock",
		"PUT /actions",
		"PATCH /vm",
		"PUT /snapshot/create",
		"PUT /snapshot/load",
	}

	for _, ep := range expected {
		if !calledEndpoints[ep] {
			t.Errorf("expected endpoint %s was not called", ep)
		}
	}
}

func TestLoadSnapshotWithOptions_OverridesPayload(t *testing.T) {
	tmpDir, err := os.MkdirTemp("/tmp", "fc-snap-opt-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	sockPath := filepath.Join(tmpDir, "fc.sock")
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer l.Close()

	var got SnapshotLoadParams
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/snapshot/load" {
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode payload: %v", err)
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.NotFound(w, r)
		}),
	}
	go server.Serve(l)
	defer server.Close()

	client := NewClient(sockPath)
	err = client.LoadSnapshotWithOptions(context.Background(), SnapshotLoadParams{
		SnapshotPath: "/vms/v1/vm.snap",
		MemFilePath:  "/vms/v1/vm.mem",
		ResumeVM:     true,
		NetworkOverrides: []NetworkOverride{
			{IfaceID: "eth0", HostDevName: "mftap-new1"},
		},
		VsockOverride: &VsockOverride{UdsPath: "vsock.sock"},
	})
	if err != nil {
		t.Fatalf("LoadSnapshotWithOptions failed: %v", err)
	}
	if !got.ResumeVM || got.SnapshotPath != "/vms/v1/vm.snap" || got.MemFilePath != "/vms/v1/vm.mem" {
		t.Fatalf("unexpected basic fields: %+v", got)
	}
	if len(got.NetworkOverrides) != 1 || got.NetworkOverrides[0].IfaceID != "eth0" || got.NetworkOverrides[0].HostDevName != "mftap-new1" {
		t.Fatalf("unexpected network overrides: %+v", got.NetworkOverrides)
	}
	if got.VsockOverride == nil || got.VsockOverride.UdsPath != "vsock.sock" {
		t.Fatalf("unexpected vsock override: %+v", got.VsockOverride)
	}
}

func TestLoadSnapshotWithOptionsFallbackOnLegacyFirecracker(t *testing.T) {
	tmpDir := t.TempDir()
	sockPath := filepath.Join(tmpDir, "fc-legacy.sock")

	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer l.Close()

	var attempts int
	var lastParams SnapshotLoadParams
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.URL.Path == "/snapshot/load" {
				attempts++
				var p SnapshotLoadParams
				_ = json.NewDecoder(r.Body).Decode(&p)
				lastParams = p
				if len(p.NetworkOverrides) > 0 || p.VsockOverride != nil {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"fault_message":"An error occurred when deserializing the json body of a request: unknown field ` + "`network_overrides`" + `"}`))
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.NotFound(w, r)
		}),
	}
	go server.Serve(l)
	defer server.Close()

	client := NewClient(sockPath)
	err = client.LoadSnapshotWithOptions(context.Background(), SnapshotLoadParams{
		SnapshotPath: "/vms/v1/vm.snap",
		MemFilePath:  "/vms/v1/vm.mem",
		ResumeVM:     true,
		NetworkOverrides: []NetworkOverride{
			{IfaceID: "eth0", HostDevName: "mftap-new1"},
		},
		VsockOverride: &VsockOverride{UdsPath: "vsock.sock"},
	})
	if err != nil {
		t.Fatalf("LoadSnapshotWithOptions fallback failed: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts (override then legacy fallback), got %d", attempts)
	}
	if len(lastParams.NetworkOverrides) != 0 || lastParams.VsockOverride != nil {
		t.Fatalf("expected fallback request to omit overrides, got %+v", lastParams)
	}
}

func TestWaitForSocketContextCancelAndEarlyExit(t *testing.T) {
	missingSock := filepath.Join(t.TempDir(), "missing.sock")

	// timeout <= 0 must return immediately without looping.
	start := time.Now()
	if err := WaitForSocketContext(context.Background(), missingSock, 0, nil); err == nil {
		t.Fatalf("expected error for timeout <= 0")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("WaitForSocketContext(timeout=0) took too long: %v", time.Since(start))
	}

	// Context cancellation must abort wait promptly.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start = time.Now()
	if err := WaitForSocketContext(ctx, missingSock, 5*time.Second, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("WaitForSocketContext did not respect cancel promptly: %v", time.Since(start))
	}

	// checkAlive returning early-exit error aborts immediately.
	earlyErr := errors.New("child exited")
	if err := WaitForSocketContext(context.Background(), missingSock, 5*time.Second, func() error {
		return earlyErr
	}); !errors.Is(err, earlyErr) {
		t.Fatalf("expected earlyErr, got %v", err)
	}
}

func TestLaunchProcessClosesParentLogFD(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "fc.log")
	sockPath := filepath.Join(tmpDir, "fc.sock")

	countLogFDs := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			return -1
		}
		n := 0
		for _, e := range entries {
			if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && target == logPath {
				n++
			}
		}
		return n
	}

	cmd, err := LaunchProcess("/bin/true", sockPath, "vm-fd-test", logPath)
	if err != nil {
		t.Fatalf("LaunchProcess: %v", err)
	}
	_ = cmd.Wait()

	if fds := countLogFDs(); fds > 0 {
		t.Fatalf("LaunchProcess leaked %d open parent FD(s) to %s", fds, logPath)
	}
}
