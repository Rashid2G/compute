package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func TestDetectCapabilities(t *testing.T) {
	caps := DetectCapabilities()
	if caps == nil {
		t.Fatalf("expected non-nil capabilities")
	}
	arch, ok := caps["architecture"].(string)
	if !ok || arch == "" {
		t.Fatalf("expected valid architecture, got %v", caps["architecture"])
	}
	cpus, ok := caps["cpus"].(int)
	if !ok || cpus <= 0 {
		t.Fatalf("expected cpus > 0, got %v", caps["cpus"])
	}
}

func TestWorkerClientHandshake(t *testing.T) {
	// Setup mock server
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/v1/worker/connect") {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// Read hello
		_, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var hello api.WorkerHello
		if err := json.Unmarshal(b, &hello); err != nil {
			return
		}

		// Send hello_ack
		ack := api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{
				Version:  1,
				Type:     "worker.hello_ack",
				WorkerID: "worker-mock-1",
			},
			Accepted: true,
			WorkerID: "worker-mock-1",
		}
		ackBytes, _ := json.Marshal(ack)
		_ = conn.Write(r.Context(), websocket.MessageText, ackBytes)

		// Send an assignment
		assign := api.WorkerAssignment{
			WorkerMessage: api.WorkerMessage{
				Version:  1,
				Type:     "worker.assignment",
				JobID:    "job-mock-1",
				WorkerID: "worker-mock-1",
			},
			LeaseID:   "lease-1",
			AttemptID: "attempt-1",
			Spec: api.JobSpec{
				Command: []string{"echo", "worker test passed"},
			},
		}
		assignBytes, _ := json.Marshal(assign)
		_ = conn.Write(r.Context(), websocket.MessageText, assignBytes)

		// Read assignment_ack
		_, ackRaw, _ := conn.Read(r.Context())
		var assignAck api.WorkerAssignmentAck
		_ = json.Unmarshal(ackRaw, &assignAck)

		// Read log chunks and workload event
		for {
			_, msgRaw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var head api.WorkerMessage
			if err := json.Unmarshal(msgRaw, &head); err != nil {
				continue
			}
			if head.Type == "worker.workload_event" {
				return
			}
		}
	})

	srv := httptest.NewServer(handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			Name:            "test-worker",
			Token:           "test-token",
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- client.Run(ctx)
	}()

	select {
	case <-time.After(1 * time.Second):
		cancel()
	case err := <-errCh:
		if err != nil && !strings.Contains(err.Error(), "context canceled") && websocket.CloseStatus(err) != websocket.StatusNormalClosure {
			t.Fatalf("worker run failed: %v", err)
		}
	}
}

func TestDetectCapabilities_IncludesAvailableAndCPUUsage(t *testing.T) {
	caps := DetectCapabilities()
	for _, k := range []string{"architecture", "vcpus", "cpus", "memory_mb", "memory_available_mb", "disk_mb", "disk_available_mb", "virtualization", "cpu_usage_percent"} {
		if _, ok := caps[k]; !ok {
			t.Fatalf("expected capability %q to be present, got %+v", k, caps)
		}
	}
}

func TestLoadConfig_AppliesDefaultsBeforeControlPlaneError(t *testing.T) {
	t.Setenv("COMPUTE_CONTROL_PLANE", "")
	t.Setenv("COMPUTE_WORKER_NAME", "")
	t.Setenv("COMPUTE_WORKER_MAX_VCPUS", "4")
	t.Setenv("COMPUTE_WORKER_MAX_MEMORY_MB", "4096")
	t.Setenv("COMPUTE_WORKER_MAX_DISK_MB", "20480")

	c, err := LoadConfig("")
	if err == nil {
		t.Fatalf("expected error when control plane URL is unset")
	}
	if c.Name == "" || c.StateDir == "" || c.VMsDir == "" || c.BootTimeout <= 0 {
		t.Fatalf("expected defaults to be applied even when ControlPlaneURL is missing, got %+v", c)
	}
	if c.MaxVCPUs != 4 || c.MaxMemoryMB != 4096 || c.MaxDiskMB != 20480 {
		t.Fatalf("expected max resource env vars parsed, got %+v", c)
	}
}

func TestWorkerClient_SendsPoolIDAndMaxCaps(t *testing.T) {
	gotHello := make(chan api.WorkerHello, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var hello api.WorkerHello
		if err := json.Unmarshal(b, &hello); err == nil {
			select {
			case gotHello <- hello:
			default:
			}
		}
		ack := api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.hello_ack", WorkerID: "nod_pool"},
			Accepted:      true,
			WorkerID:      "nod_pool",
			PoolID:        "gpu-pool",
		}
		raw, _ := json.Marshal(ack)
		_ = conn.Write(r.Context(), websocket.MessageText, raw)
		<-r.Context().Done()
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			Name:            "gpu-worker-1",
			PoolID:          "gpu-pool",
			Token:           "tok-1",
			MaxVCPUs:        8,
			MaxMemoryMB:     16384,
			MaxDiskMB:       102400,
		},
	}
	go func() { _ = client.Run(ctx) }()

	select {
	case h := <-gotHello:
		if h.PoolID != "gpu-pool" {
			t.Fatalf("expected hello.PoolID=gpu-pool, got %q", h.PoolID)
		}
		if v, _ := h.Capabilities["max_vcpus"].(float64); int(v) != 8 {
			t.Fatalf("expected max_vcpus=8 in capabilities, got %+v", h.Capabilities)
		}
		if v, _ := h.Capabilities["max_memory_mb"].(float64); int(v) != 16384 {
			t.Fatalf("expected max_memory_mb=16384, got %+v", h.Capabilities)
		}
		if v, _ := h.Capabilities["max_disk_mb"].(float64); int(v) != 102400 {
			t.Fatalf("expected max_disk_mb=102400, got %+v", h.Capabilities)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for WorkerHello")
	}
}

func TestValidateTunnelTarget(t *testing.T) {
	blocked := []string{
		"169.254.169.254:80",
		"169.254.0.1:443",
		"0.0.0.0:22",
		"[::]:22",
		"224.0.0.1:80",
		"172.16.0.2:0",
		"172.16.0.2:65536",
		"172.16.0.2",
		"",
	}
	for _, target := range blocked {
		if err := validateTunnelTarget(target); err == nil {
			t.Fatalf("expected tunnel target %q to be rejected", target)
		}
	}

	allowed := []string{
		"172.16.0.2:22",
		"127.0.0.1:8080",
		"localhost:3000",
	}
	for _, target := range allowed {
		if err := validateTunnelTarget(target); err != nil {
			t.Fatalf("expected tunnel target %q to be allowed, got %v", target, err)
		}
	}
}

func TestWorkerClient_DrainUndrainAndRejectsAssignments(t *testing.T) {
	rejectCh := make(chan api.WorkerAssignmentReject, 1)
	hbStatuses := make(chan string, 16)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// 1. Handshake
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.hello_ack", WorkerID: "wrk-drain-1"},
			Accepted:      true,
			WorkerID:      "wrk-drain-1",
			PoolID:        "default",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, ack)

		// 2. Send worker.drain
		drain, _ := json.Marshal(api.WorkerDrain{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.drain", WorkerID: "wrk-drain-1"},
			Reason:        "rolling upgrade",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, drain)

		// 3. Send worker.assignment while draining
		time.Sleep(80 * time.Millisecond)
		assign, _ := json.Marshal(api.WorkerAssignment{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.assignment", JobID: "job-drain-1", WorkerID: "wrk-drain-1"},
			LeaseID:       "lease-drain-1",
			AttemptID:     "att-drain-1",
			Spec:          api.JobSpec{Command: []string{"echo", "should-not-run"}},
		})
		_ = conn.Write(r.Context(), websocket.MessageText, assign)

		sentUndrain := false
		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var head api.WorkerMessage
			if err := json.Unmarshal(raw, &head); err != nil {
				continue
			}
			switch head.Type {
			case "worker.heartbeat":
				var hb api.WorkerHeartbeat
				if err := json.Unmarshal(raw, &hb); err == nil {
					select {
					case hbStatuses <- hb.Status:
					default:
					}
					if hb.Status == "draining" && !sentUndrain {
						sentUndrain = true
						go func() {
							time.Sleep(120 * time.Millisecond)
							undrain, _ := json.Marshal(api.WorkerDrain{
								WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.undrain", WorkerID: "wrk-drain-1"},
							})
							_ = conn.Write(r.Context(), websocket.MessageText, undrain)
						}()
					}
				}
			case "worker.assignment_reject":
				var rej api.WorkerAssignmentReject
				if err := json.Unmarshal(raw, &rej); err == nil {
					select {
					case rejectCh <- rej:
					default:
					}
				}
			}
		}
	})

	srv := httptest.NewServer(handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			Name:            "drain-worker",
			Token:           "tok-drain",
			HealthListen:    "-",
		},
	}
	go func() { _ = client.Run(ctx) }()

	select {
	case rej := <-rejectCh:
		if rej.Code != "draining" || rej.LeaseID != "lease-drain-1" {
			t.Fatalf("expected draining rejection for lease-drain-1, got %+v", rej)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for worker.assignment_reject")
	}

	sawDrainingHB := false
	sawReadyHB := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && (!sawDrainingHB || !sawReadyHB) {
		select {
		case st := <-hbStatuses:
			if st == "draining" {
				sawDrainingHB = true
			} else if st == "ready" && sawDrainingHB {
				sawReadyHB = true
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !sawDrainingHB || !sawReadyHB {
		t.Fatalf("expected heartbeat transition draining->ready, got sawDraining=%v sawReady=%v", sawDrainingHB, sawReadyHB)
	}
	if client.Draining() {
		t.Fatalf("expected client.Draining() == false after worker.undrain")
	}
}

type noopNetRunner struct{}

func (noopNetRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, nil
}

func TestWorkerRPC_VMListAndUpdateConfig(t *testing.T) {
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imagesDir, "ubuntu-24.04.ext4"), []byte("dummy rootfs"), 0o600); err != nil {
		t.Fatal(err)
	}
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "ubuntu-24.04.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "10.91.0.0/24"}, noopNetRunner{})
	if err != nil {
		t.Fatal(err)
	}
	vmMgr := vm.NewManager(vm.Config{
		Resources: config.ResourceLimits{
			MaxTotalVCPUs:      4,
			MaxTotalMemoryMB:   2048,
			MaxTotalDiskMB:     20480,
			MinFreeDiskSpaceMB: 0,
		},
	}, store, netMgr, storMgr)

	created, err := vmMgr.CreateVM(context.Background(), vm.CreateRequest{
		Name:     "rpc-test-vm",
		VCPUs:    1,
		MemoryMB: 256,
		DiskMB:   512,
	})
	if err != nil {
		t.Fatalf("CreateVM failed: %v", err)
	}

	client := &Client{VMManager: vmMgr}

	listRes, err := client.dispatchRPC(context.Background(), api.WorkerRPCRequest{
		Method: "vm.list",
	})
	if err != nil {
		t.Fatalf("vm.list rpc failed: %v", err)
	}
	vms, ok := listRes.([]*db.VM)
	if !ok || len(vms) != 1 || vms[0].ID != created.ID {
		t.Fatalf("unexpected vm.list response: %#v", listRes)
	}

	prot := true
	desc := "updated over rpc"
	updPayload, _ := json.Marshal(api.WorkerVMUpdateConfigRequest{
		VMID:        created.ID,
		Protected:   &prot,
		Description: &desc,
	})
	updRes, err := client.dispatchRPC(context.Background(), api.WorkerRPCRequest{
		Method:  "vm.update_config",
		Payload: updPayload,
	})
	if err != nil {
		t.Fatalf("vm.update_config rpc failed: %v", err)
	}
	updatedVM, ok := updRes.(*db.VM)
	if !ok || !updatedVM.Protected || updatedVM.Description != desc {
		t.Fatalf("unexpected vm.update_config response: %#v", updRes)
	}
}

func TestLoadConfig_CgroupParentEnv(t *testing.T) {
	t.Setenv("COMPUTE_CONTROL_PLANE", "http://127.0.0.1:8080")
	t.Setenv("COMPUTE_CGROUP_PARENT", "/sys/fs/cgroup/custom-worker")
	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.CgroupParent != "/sys/fs/cgroup/custom-worker" {
		t.Fatalf("CgroupParent = %q, want /sys/fs/cgroup/custom-worker", cfg.CgroupParent)
	}
}

func TestWorkerHello_IncludesConfiguredWorkerID(t *testing.T) {
	gotHello := make(chan api.WorkerHello, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var hello api.WorkerHello
		if err := json.Unmarshal(b, &hello); err == nil {
			select {
			case gotHello <- hello:
			default:
			}
		}
		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 1, Type: "worker.hello_ack", WorkerID: "wrk-pinned-1"},
			Accepted:      true,
			WorkerID:      "wrk-pinned-1",
			PoolID:        "default",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, ack)
		<-r.Context().Done()
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			WorkerID:        "wrk-pinned-1",
			Name:            "worker-pinned",
			PoolID:          "default",
			Token:           "tok-pinned",
		},
	}
	go func() { _ = client.Run(ctx) }()

	select {
	case h := <-gotHello:
		if h.WorkerID != "wrk-pinned-1" {
			t.Fatalf("expected WorkerHello.WorkerID=wrk-pinned-1, got %q", h.WorkerID)
		}
		if h.ID != "wrk-pinned-1" {
			t.Fatalf("expected WorkerHello.ID=wrk-pinned-1, got %q", h.ID)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for WorkerHello")
	}
}

func TestWorkerRPC_EnsureSSHD(t *testing.T) {
	root := t.TempDir()
	store, err := db.NewStore(filepath.Join(root, "worker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imagesDir, "ubuntu-24.04.ext4"), []byte("dummy rootfs"), 0o600); err != nil {
		t.Fatal(err)
	}
	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: imagesDir,
		VMsDir:        filepath.Join(root, "vms"),
		DefaultRootfs: "ubuntu-24.04.ext4",
	})
	if err != nil {
		t.Fatal(err)
	}
	netMgr, err := network.NewManager(network.Config{SubnetCIDR: "10.92.0.0/24"}, noopNetRunner{})
	if err != nil {
		t.Fatal(err)
	}
	vmMgr := vm.NewManager(vm.Config{
		Resources: config.ResourceLimits{
			MaxTotalVCPUs:      4,
			MaxTotalMemoryMB:   2048,
			MaxTotalDiskMB:     20480,
			MinFreeDiskSpaceMB: 0,
		},
	}, store, netMgr, storMgr)

	v := &db.VM{
		ID:         "rpc-sshd-vm",
		InternalID: "ins_rpc_sshd",
		OwnerID:    "default",
		Name:       "rpc-sshd-vm",
		Status:     db.StatusRunning,
		IPAddress:  "172.16.0.44",
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
	if err := store.SaveVM(context.Background(), v); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("/tmp", "wrk-ensure-sshd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "vsock.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	called := make(chan agent.Request, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				rd := bufio.NewReader(conn)
				if _, err := rd.ReadString('\n'); err != nil {
					return
				}
				_, _ = conn.Write([]byte("OK 10000\n"))
				raw, err := rd.ReadBytes('\n')
				if err != nil {
					return
				}
				var req agent.Request
				if err := json.Unmarshal(raw, &req); err != nil {
					return
				}
				select {
				case called <- req:
				default:
				}
				resp, _ := json.Marshal(agent.Response{Status: agent.StatusOK, ExitCode: 0})
				_, _ = conn.Write(append(resp, '\n'))
			}(c)
		}
	}()
	vmMgr.SetAgentClient(v.ID, agent.NewClient(sockPath, agent.DefaultVsockPort))

	client := &Client{VMManager: vmMgr}
	payload, _ := json.Marshal(api.WorkerVMIDRequest{VMID: v.InternalID})
	res, err := client.dispatchRPC(context.Background(), api.WorkerRPCRequest{
		Method:  "vm.ensure_sshd",
		Payload: payload,
	})
	if err != nil {
		t.Fatalf("vm.ensure_sshd rpc failed: %v", err)
	}
	resMap, ok := res.(map[string]interface{})
	if !ok || resMap["status"] != "ensured" {
		t.Fatalf("unexpected vm.ensure_sshd result: %#v", res)
	}
	select {
	case req := <-called:
		if !strings.Contains(req.Command, "/usr/sbin/sshd") {
			t.Fatalf("expected sshd start command, got %q", req.Command)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for vsock EnsureGuestSSHD call")
	}
}

func TestDetectRuntimes_AllPresentAndRootfulPodman(t *testing.T) {
	dir := t.TempDir()
	fcPath := filepath.Join(dir, "firecracker")
	if err := os.WriteFile(fcPath, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := runtimeProbe{
		arch:    "amd64",
		openKVM: func() error { return nil },
		statFile: func(name string) (os.FileInfo, error) {
			return os.Stat(name)
		},
		lookPath: func(bin string) (string, error) {
			switch bin {
			case "qemu-system-x86_64", "qemu-img", "podman":
				return "/usr/bin/" + bin, nil
			default:
				return "", os.ErrNotExist
			}
		},
		execOutput: func(name string, args ...string) ([]byte, error) {
			switch {
			case strings.Contains(name, "firecracker"):
				return []byte("Firecracker v1.9.1\n"), nil
			case strings.Contains(name, "qemu-system-x86_64"):
				return []byte("QEMU emulator version 8.2.2 (Debian 1:8.2.2)\n"), nil
			case strings.Contains(name, "podman") && len(args) == 1 && args[0] == "--version":
				return []byte("podman version 4.9.3\n"), nil
			case strings.Contains(name, "podman") && len(args) == 3 && args[0] == "info":
				return []byte(`{"host":{"security":{"rootless":false}}}`), nil
			default:
				return nil, os.ErrNotExist
			}
		},
		geteuid: func() int { return 0 },
	}

	rts := detectRuntimes(fcPath, true, p)
	fc := rts["firecracker"]
	if !fc.Available || fc.Version != "v1.9.1" || !fc.RequiresKVM || !fc.SupportsSuspend || !fc.SupportsDiskExport || !fc.SupportsConsole || !fc.SupportsBridgeNet || !fc.Features["jailer"] {
		t.Fatalf("unexpected firecracker runtime capability: %+v", fc)
	}
	qemu := rts["qemu"]
	if !qemu.Available || qemu.Version != "8.2.2" || !qemu.RequiresKVM || !qemu.SupportsSuspend || !qemu.SupportsDiskExport || !qemu.SupportsConsole || !qemu.SupportsBridgeNet || !qemu.Features["qemu_img"] {
		t.Fatalf("unexpected qemu runtime capability: %+v", qemu)
	}
	pm := rts["podman"]
	if !pm.Available || pm.Version != "4.9.3" || pm.RequiresKVM || !pm.SupportsSuspend || pm.SupportsDiskExport || !pm.SupportsConsole || !pm.SupportsBridgeNet || pm.ReasonUnavailable != "" {
		t.Fatalf("unexpected podman runtime capability: %+v", pm)
	}
}

func TestDetectRuntimes_RootlessPodmanAndNoKVM(t *testing.T) {
	p := runtimeProbe{
		arch:     "arm64",
		openKVM:  func() error { return os.ErrNotExist },
		statFile: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		lookPath: func(bin string) (string, error) {
			if bin == "podman" {
				return "/usr/bin/podman", nil
			}
			return "", os.ErrNotExist
		},
		execOutput: func(name string, args ...string) ([]byte, error) {
			if len(args) == 1 && args[0] == "--version" {
				return []byte("podman version 5.0.0\n"), nil
			}
			if len(args) == 3 && args[0] == "info" {
				return []byte(`{"host":{"security":{"rootless":true}}}`), nil
			}
			return nil, os.ErrNotExist
		},
		geteuid: func() int { return 1000 },
	}

	rts := detectRuntimes("/nonexistent/firecracker", false, p)
	if rts["firecracker"].Available || rts["firecracker"].ReasonUnavailable == "" {
		t.Fatalf("expected firecracker unavailable without KVM/bin, got %+v", rts["firecracker"])
	}
	if rts["qemu"].Available || !strings.Contains(rts["qemu"].ReasonUnavailable, "qemu-system-aarch64") || !strings.Contains(rts["qemu"].ReasonUnavailable, "qemu-img") {
		t.Fatalf("expected qemu unavailable on arm64 with clear reason, got %+v", rts["qemu"])
	}
	pm := rts["podman"]
	if !pm.Available || pm.SupportsBridgeNet || !strings.Contains(pm.ReasonUnavailable, "rootless") || !pm.Features["rootless"] {
		t.Fatalf("expected rootless podman available with SupportsBridgeNet=false and reason, got %+v", pm)
	}
}

func TestDetectRuntimes_NonRootWithRootfulPodmanSocket(t *testing.T) {
	p := runtimeProbe{
		arch:     "amd64",
		openKVM:  func() error { return os.ErrNotExist },
		statFile: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		lookPath: func(bin string) (string, error) {
			if bin == "podman" {
				return "/usr/bin/podman", nil
			}
			return "", os.ErrNotExist
		},
		execOutput: func(name string, args ...string) ([]byte, error) {
			if len(args) == 1 && args[0] == "--version" {
				return []byte("podman version 4.9.0\n"), nil
			}
			if len(args) == 3 && args[0] == "info" {
				return []byte(`{"host":{"security":{"rootless":false}}}`), nil
			}
			return nil, os.ErrNotExist
		},
		geteuid: func() int { return 1000 },
	}

	rts := detectRuntimes("/nonexistent/firecracker", false, p)
	pm := rts["podman"]
	if !pm.Available || !pm.SupportsBridgeNet || pm.ReasonUnavailable != "" || !pm.Features["rootful"] {
		t.Fatalf("expected podman rootful via podman info, got %+v", pm)
	}
}

func TestWorkerHello_ProtocolV2CapabilitiesAndFeatures(t *testing.T) {
	gotHello := make(chan api.WorkerHello, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, b, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var hello api.WorkerHello
		if err := json.Unmarshal(b, &hello); err == nil {
			select {
			case gotHello <- hello:
			default:
			}
		}
		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: ProtocolVersion, Type: "worker.hello_ack", WorkerID: "wrk-v2"},
			Accepted:      true,
			WorkerID:      "wrk-v2",
		})
		_ = conn.Write(r.Context(), websocket.MessageText, ack)
		<-r.Context().Done()
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			Name:            "v2-worker",
			Token:           "tok-v2",
			JailerEnabled:   true,
		},
	}
	go func() { _ = client.Run(ctx) }()

	select {
	case h := <-gotHello:
		if h.Version != 2 {
			t.Fatalf("expected WorkerHello.Version=2, got %d", h.Version)
		}
		wantFeatures := []string{"multi_runtime", "virtual_networks", "node_dns", FeaturePodmanDefaultBaseImage, "host_probe", "host_provision", "host_uninstall", "host_shell"}
		if len(h.Features) != len(wantFeatures) {
			t.Fatalf("expected features %v, got %v", wantFeatures, h.Features)
		}
		for i, f := range wantFeatures {
			if h.Features[i] != f {
				t.Fatalf("expected features[%d]=%q, got %q", i, f, h.Features[i])
			}
		}
		for _, rt := range []string{"firecracker", "qemu", "podman"} {
			if _, ok := h.Runtimes[rt]; !ok {
				t.Fatalf("expected runtime %q in WorkerHello.Runtimes, got %+v", rt, h.Runtimes)
			}
		}
		if v, _ := h.Capabilities["protocol_version"].(float64); int(v) != 2 {
			t.Fatalf("expected capabilities.protocol_version=2, got %+v", h.Capabilities["protocol_version"])
		}
		if _, ok := h.Capabilities["virtualization"]; !ok {
			t.Fatalf("expected legacy virtualization capability preserved")
		}
		if jailer, _ := h.Capabilities["jailer_enabled"].(bool); !jailer {
			t.Fatalf("expected legacy jailer_enabled=true preserved")
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for v2 WorkerHello")
	}
}

func TestWorkerClient_NetworkSyncDispatch(t *testing.T) {
	t.Run("dispatches_dns_and_wg_without_blocking_read_loop", func(t *testing.T) {
		dnsEntered := make(chan api.WorkerNetworkDNSSync, 1)
		dnsRelease := make(chan struct{})
		dnsDone := make(chan struct{})
		wgReceived := make(chan api.WorkerNetworkWGSync, 1)

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			ack, _ := json.Marshal(api.WorkerHelloAck{
				WorkerMessage: api.WorkerMessage{Version: ProtocolVersion, Type: "worker.hello_ack", WorkerID: "wrk-net-1"},
				Accepted:      true,
				WorkerID:      "wrk-net-1",
			})
			_ = conn.Write(r.Context(), websocket.MessageText, ack)

			dnsMsg, _ := json.Marshal(api.WorkerNetworkDNSSync{
				WorkerMessage: api.WorkerMessage{Version: ProtocolVersion, Type: "network.dns.sync", WorkerID: "wrk-net-1"},
				NetworkID:     "net-1",
				NetworkName:   "app-net",
				GatewayIP:     "10.100.0.1",
				EgressMode:    "nat",
				Records:       map[string]string{"web.app-net.internal": "10.100.0.2"},
			})
			_ = conn.Write(r.Context(), websocket.MessageText, dnsMsg)

			wgMsg, _ := json.Marshal(api.WorkerNetworkWGSync{
				WorkerMessage: api.WorkerMessage{Version: ProtocolVersion, Type: "network.wg.sync", WorkerID: "wrk-net-1"},
				NetworkID:     "net-1",
				Peers: []api.WorkerWGPeer{
					{
						NodeID:     "wrk-net-2",
						PublicKey:  "pub-key-2",
						Endpoint:   "203.0.113.2:51820",
						AllowedIPs: []string{"10.100.0.10/32"},
					},
				},
			})
			_ = conn.Write(r.Context(), websocket.MessageText, wgMsg)

			<-r.Context().Done()
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		client := &Client{
			Config: Config{
				ControlPlaneURL: srv.URL,
				Name:            "net-worker",
				Token:           "tok-net",
			},
			OnNetworkDNSSync: func(ctx context.Context, msg api.WorkerNetworkDNSSync) error {
				dnsEntered <- msg
				select {
				case <-dnsRelease:
				case <-ctx.Done():
					return ctx.Err()
				}
				close(dnsDone)
				return nil
			},
			OnNetworkWGSync: func(ctx context.Context, msg api.WorkerNetworkWGSync) error {
				wgReceived <- msg
				return nil
			},
		}
		go func() { _ = client.Run(ctx) }()

		var gotDNS api.WorkerNetworkDNSSync
		select {
		case gotDNS = <-dnsEntered:
		case <-ctx.Done():
			t.Fatal("timed out waiting for network.dns.sync callback")
		}

		// WG sync must be dispatched while DNS callback is still blocked.
		var gotWG api.WorkerNetworkWGSync
		select {
		case gotWG = <-wgReceived:
		case <-ctx.Done():
			t.Fatal("timed out waiting for network.wg.sync callback (read loop blocked?)")
		}
		close(dnsRelease)

		select {
		case <-dnsDone:
		case <-ctx.Done():
			t.Fatal("timed out waiting for network.dns.sync callback to finish")
		}

		if gotDNS.NetworkID != "net-1" || gotDNS.NetworkName != "app-net" || gotDNS.GatewayIP != "10.100.0.1" || gotDNS.EgressMode != "nat" {
			t.Fatalf("unexpected network.dns.sync payload: %+v", gotDNS)
		}
		if gotDNS.Records["web.app-net.internal"] != "10.100.0.2" {
			t.Fatalf("unexpected DNS records: %+v", gotDNS.Records)
		}
		if gotWG.NetworkID != "net-1" || len(gotWG.Peers) != 1 || gotWG.Peers[0].NodeID != "wrk-net-2" || gotWG.Peers[0].PublicKey != "pub-key-2" {
			t.Fatalf("unexpected network.wg.sync payload: %+v", gotWG)
		}
		if len(gotWG.Peers[0].AllowedIPs) != 1 || gotWG.Peers[0].AllowedIPs[0] != "10.100.0.10/32" {
			t.Fatalf("unexpected WG peer allowed_ips: %+v", gotWG.Peers[0].AllowedIPs)
		}
	})

	t.Run("nil_callbacks_and_invalid_json_do_not_panic_or_stall", func(t *testing.T) {
		gotHeartbeat := make(chan struct{}, 1)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			ack, _ := json.Marshal(api.WorkerHelloAck{
				WorkerMessage: api.WorkerMessage{Version: ProtocolVersion, Type: "worker.hello_ack", WorkerID: "wrk-net-nil"},
				Accepted:      true,
				WorkerID:      "wrk-net-nil",
			})
			_ = conn.Write(r.Context(), websocket.MessageText, ack)

			frames := []string{
				`{"protocol_version":2,"type":"network.dns.sync","network_id":"net-1"}`,
				`{"protocol_version":2,"type":"network.wg.sync","network_id":"net-1"}`,
				`{"protocol_version":2,"type":"network.dns.sync","records":"not-a-map"}`,
				`{"protocol_version":2,"type":"network.wg.sync","peers":"not-a-slice"}`,
				`{"protocol_version":2,"type":"worker.undrain","worker_id":"wrk-net-nil"}`,
			}
			for _, f := range frames {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(f))
			}

			for {
				_, raw, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var head api.WorkerMessage
				if json.Unmarshal(raw, &head) == nil && head.Type == "worker.heartbeat" {
					select {
					case gotHeartbeat <- struct{}{}:
					default:
					}
					return
				}
			}
		})
		srv := httptest.NewServer(handler)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		client := &Client{
			Config: Config{
				ControlPlaneURL: srv.URL,
				Name:            "net-worker-nil",
				Token:           "tok-net-nil",
			},
		}
		go func() { _ = client.Run(ctx) }()

		select {
		case <-gotHeartbeat:
		case <-ctx.Done():
			t.Fatal("timed out waiting for heartbeat after nil-callback network sync frames")
		}
	})
}
