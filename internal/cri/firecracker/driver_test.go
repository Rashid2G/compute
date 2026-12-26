package firecracker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/cri"
	fcclient "github.com/Rashid2G/compute/internal/firecracker"
)

type fakeAPIClient struct {
	bootSource fcclient.BootSource
	drives     []fcclient.Drive
	vsock      fcclient.VsockConfig
	started    bool
}

func (f *fakeAPIClient) SetMachineConfig(context.Context, fcclient.MachineConfig) error { return nil }
func (f *fakeAPIClient) SetBootSource(_ context.Context, bs fcclient.BootSource) error {
	f.bootSource = bs
	return nil
}
func (f *fakeAPIClient) AttachDrive(_ context.Context, d fcclient.Drive) error {
	f.drives = append(f.drives, d)
	return nil
}
func (f *fakeAPIClient) AttachNetworkInterface(context.Context, fcclient.NetworkInterface) error {
	return nil
}
func (f *fakeAPIClient) SetVsock(_ context.Context, v fcclient.VsockConfig) error {
	f.vsock = v
	return nil
}
func (f *fakeAPIClient) SetEntropy(context.Context) error                         { return nil }
func (f *fakeAPIClient) SetBalloon(context.Context, fcclient.BalloonConfig) error { return nil }
func (f *fakeAPIClient) StartInstance(context.Context) error {
	f.started = true
	return nil
}
func (f *fakeAPIClient) Pause(context.Context) error                          { return nil }
func (f *fakeAPIClient) Resume(context.Context) error                         { return nil }
func (f *fakeAPIClient) CreateSnapshot(context.Context, string, string) error { return nil }
func (f *fakeAPIClient) LoadSnapshotWithOptions(context.Context, fcclient.SnapshotLoadParams) error {
	return nil
}
func (f *fakeAPIClient) SendCtrlAltDel(context.Context) error { return nil }

type fakeAgentClient struct {
	pingFailures atomic.Int32
	execFailures atomic.Int32
	pingCalls    atomic.Int32
	execCalls    atomic.Int32
}

func (a *fakeAgentClient) Ping(context.Context) error {
	a.pingCalls.Add(1)
	if a.pingFailures.Add(-1) >= 0 {
		return agent.ErrVsockConnect
	}
	return nil
}

func (a *fakeAgentClient) Exec(_ context.Context, req agent.Request) (*agent.Response, error) {
	a.execCalls.Add(1)
	if a.execFailures.Add(-1) >= 0 {
		return nil, agent.ErrVsockConnect
	}
	return &agent.Response{
		Status:      agent.StatusOK,
		ExitCode:    0,
		StdoutBytes: []byte("ok:" + strings.Join(req.Cmd, " ")),
	}, nil
}

func (a *fakeAgentClient) StartBinaryStreamSession(context.Context, agent.Request) (*agent.BinaryStreamSession, error) {
	return nil, agent.ErrVsockConnect
}

func (a *fakeAgentClient) Shutdown(context.Context) error { return nil }

func TestCreateAutoResolvesImagesAndClonesRootfs(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseKernel := filepath.Join(imagesDir, "vmlinux")
	baseRootfs := filepath.Join(imagesDir, "rootfs.ext4")
	if err := os.WriteFile(baseKernel, []byte("\x7fELFkernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baseRootfs, []byte("base-rootfs-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	api := &fakeAPIClient{}
	ag := &fakeAgentClient{}
	ag.pingFailures.Store(1)
	ag.execFailures.Store(1)

	drv := NewDriver(Config{
		StateDir:          stateDir,
		AgentReadyTimeout: 2 * time.Second,
		APIClientFactory:  func(string) APIClient { return api },
		AgentClientFactory: func(string, int) AgentClient {
			return ag
		},
		LaunchProcess: func(string, string, string, string) (*exec.Cmd, error) {
			return &exec.Cmd{}, nil
		},
		WaitForSocket: func(string, time.Duration) error { return nil },
	})

	h, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:   "sb-fc-auto",
		Name: "web-1",
		Network: cri.NetworkAttachment{
			CIDR:    "10.88.0.10/24",
			Gateway: "10.88.0.1",
			DNS:     []string{"1.1.1.1"},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if h.VsockCID < 3 {
		t.Fatalf("expected VsockCID >= 3, got %d", h.VsockCID)
	}

	savedCfg, err := cri.LoadSandboxConfig(stateDir, "sb-fc-auto")
	if err != nil {
		t.Fatalf("LoadSandboxConfig: %v", err)
	}
	if savedCfg.KernelPath != baseKernel {
		t.Errorf("KernelPath = %q, want %q", savedCfg.KernelPath, baseKernel)
	}
	expectedCopy := filepath.Join(stateDir, "sandboxes", "sb-fc-auto", "rootfs.ext4")
	if savedCfg.RootfsPath != expectedCopy {
		t.Errorf("RootfsPath = %q, want per-sandbox copy %q", savedCfg.RootfsPath, expectedCopy)
	}
	copyData, err := os.ReadFile(expectedCopy)
	if err != nil || string(copyData) != "base-rootfs-bytes" {
		t.Fatalf("sandbox rootfs copy mismatch: err=%v data=%q", err, string(copyData))
	}

	if err := drv.Start(context.Background(), "sb-fc-auto"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !api.started {
		t.Fatal("expected StartInstance to be called")
	}
	for _, want := range []string{
		"init=/sbin/init",
		"compute.hostname=web-1",
		"compute.ip=10.88.0.10/24",
		"compute.gw=10.88.0.1",
		"compute.dns=1.1.1.1",
	} {
		if !strings.Contains(api.bootSource.BootArgs, want) {
			t.Errorf("BootArgs missing %q: %q", want, api.bootSource.BootArgs)
		}
	}
	if api.vsock.GuestCID < 3 || api.vsock.UdsPath == "" {
		t.Errorf("unexpected vsock config: %+v", api.vsock)
	}
	if ag.pingCalls.Load() < 2 {
		t.Errorf("expected Start to retry agent Ping until ready, calls=%d", ag.pingCalls.Load())
	}

	res, err := drv.Exec(context.Background(), "sb-fc-auto", cri.ExecSpec{Cmd: []string{"echo", "hi"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "ok:echo hi" {
		t.Errorf("Exec stdout = %q", string(res.Stdout))
	}
	if ag.execCalls.Load() < 2 {
		t.Errorf("expected Exec to retry transient vsock connect error, calls=%d", ag.execCalls.Load())
	}
}

func TestRestoreSanitizesInstanceIDAndWaitsForAgent(t *testing.T) {
	stateDir := t.TempDir()
	snapDir := filepath.Join(stateDir, "snap")
	if err := os.MkdirAll(snapDir, 0o755); err != nil {
		t.Fatal(err)
	}

	api := &fakeAPIClient{}
	ag := &fakeAgentClient{}
	ag.pingFailures.Store(1)

	var launchedBin, launchedVMID string
	drv := NewDriver(Config{
		StateDir:          stateDir,
		AgentReadyTimeout: 2 * time.Second,
		APIClientFactory:  func(string) APIClient { return api },
		AgentClientFactory: func(string, int) AgentClient {
			return ag
		},
		LookPath: func(string) (string, error) {
			return "", os.ErrNotExist
		},
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr/local/bin/firecracker" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		LaunchProcess: func(bin, _, vmID, _ string) (*exec.Cmd, error) {
			launchedBin = bin
			launchedVMID = vmID
			return &exec.Cmd{}, nil
		},
		WaitForSocket: func(string, time.Duration) error { return nil },
	})

	h, err := drv.Restore(context.Background(), cri.SandboxConfig{
		ID: "sbx_01RESTORE_TEST",
		Network: cri.NetworkAttachment{
			TapName: "cmptap-12345678",
		},
	}, snapDir)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if h.SandboxID != "sbx_01RESTORE_TEST" {
		t.Fatalf("handle SandboxID = %q, want sbx_01RESTORE_TEST", h.SandboxID)
	}
	if strings.Contains(launchedVMID, "_") || launchedVMID != "sbx-01RESTORE-TEST" {
		t.Fatalf("Restore launched Firecracker with unsanitized ID %q, want sbx-01RESTORE-TEST", launchedVMID)
	}
	if launchedBin != "/usr/local/bin/firecracker" {
		t.Fatalf("Restore launched binary %q, want /usr/local/bin/firecracker fallback", launchedBin)
	}
	if ag.pingCalls.Load() < 2 {
		t.Fatalf("expected Restore to wait for agent readiness via Ping, calls=%d", ag.pingCalls.Load())
	}
}
