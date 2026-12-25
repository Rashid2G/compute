package qemu

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/pkg/model"
)

type fakeQEMUAgent struct {
	execFailures atomic.Int32
	execCalls    atomic.Int32
}

func (a *fakeQEMUAgent) Ping(context.Context) error { return nil }
func (a *fakeQEMUAgent) Exec(_ context.Context, req agent.Request) (*agent.Response, error) {
	a.execCalls.Add(1)
	if a.execFailures.Add(-1) >= 0 {
		return nil, agent.ErrVsockConnect
	}
	return &agent.Response{
		Status:      agent.StatusOK,
		ExitCode:    0,
		StdoutBytes: []byte("qemu-ok:" + strings.Join(req.Cmd, " ")),
	}, nil
}
func (a *fakeQEMUAgent) StartBinaryStreamSession(context.Context, agent.Request) (*agent.BinaryStreamSession, error) {
	return nil, agent.ErrVsockConnect
}
func (a *fakeQEMUAgent) Shutdown(context.Context) error { return nil }

func TestBuildArgsDirectKernelBoot(t *testing.T) {
	cfg := cri.SandboxConfig{
		ID:         "sb-qemu-direct",
		Name:       "worker-1",
		KernelPath: "/var/lib/compute/images/vmlinux",
		RootfsPath: "/var/lib/compute/sandboxes/sb-qemu-direct/disk.qcow2",
		Resources: model.ResourceVector{
			MilliVCPU: 2000,
			MemoryMB:  512,
		},
		Network: cri.NetworkAttachment{
			TapName: "tap-q1",
			CIDR:    "10.88.0.22/24",
			Gateway: "10.88.0.1",
			DNS:     []string{"1.1.1.1", "8.8.8.8"},
		},
	}

	args := BuildArgs(cfg, LaunchArgsOptions{
		Arch:        "amd64",
		UseKVM:      true,
		QMPSock:     "/tmp/qmp.sock",
		EnableVsock: true,
		VsockCID:    100,
	})
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"-enable-kvm",
		"-kernel /var/lib/compute/images/vmlinux",
		"-append console=ttyS0 root=/dev/vda rw init=/sbin/init compute.hostname=worker-1 compute.ip=10.88.0.22/24 compute.gw=10.88.0.1 compute.dns=1.1.1.1,8.8.8.8",
		"-drive file=/var/lib/compute/sandboxes/sb-qemu-direct/disk.qcow2,format=qcow2,if=virtio,cache=writeback",
		"-device vhost-vsock-pci,guest-cid=100",
		"-device virtio-rng-pci",
		"-device virtio-balloon-pci",
		"-netdev tap,id=net0,ifname=tap-q1,script=no,downscript=no",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("BuildArgs missing %q\nfull: %s", want, joined)
		}
	}
}

func TestQEMUExecRetriesWhileGuestBoots(t *testing.T) {
	stateDir := t.TempDir()
	ag := &fakeQEMUAgent{}
	ag.execFailures.Store(1)

	drv := NewDriver(Config{
		StateDir:          stateDir,
		AgentReadyTimeout: 2 * time.Second,
		AgentClientFactory: func(uint32, uint32) AgentClient {
			return ag
		},
	})

	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:       "sb-qemu-exec",
		StateDir: stateDir,
		VsockCID: 55,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	res, err := drv.Exec(context.Background(), "sb-qemu-exec", cri.ExecSpec{Cmd: []string{"uname", "-a"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(res.Stdout) != "qemu-ok:uname -a" {
		t.Errorf("stdout = %q", string(res.Stdout))
	}
	if ag.execCalls.Load() < 2 {
		t.Errorf("expected Exec to retry on ErrVsockConnect, calls=%d", ag.execCalls.Load())
	}
}
