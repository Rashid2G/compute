package qemu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

	if err := cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID: "sb-qemu-exec",
		Runtime:   model.RuntimeQEMU,
		VsockCID:  55,
		StateDir:  stateDir,
		State:     string(cri.StateRunning),
	}); err != nil {
		t.Fatalf("SaveHandle: %v", err)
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

func TestResolveQEMUBinaryFallbacks(t *testing.T) {
	noStat := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	noLook := func(string) (string, error) { return "", errors.New("not found") }

	// Explicit path takes precedence.
	bin, err := ResolveQEMUBinary("/opt/qemu/bin/custom-qemu", "amd64", noLook, func(p string) (os.FileInfo, error) {
		if p == "/opt/qemu/bin/custom-qemu" {
			return nil, nil
		}
		return nil, os.ErrNotExist
	})
	if err != nil || bin != "/opt/qemu/bin/custom-qemu" {
		t.Fatalf("explicit resolve = %q, %v", bin, err)
	}

	// Non-existent explicit path returns an error rather than silently falling back.
	if _, err := ResolveQEMUBinary("/opt/missing-qemu", "amd64", noLook, func(p string) (os.FileInfo, error) {
		if p == "/usr/libexec/qemu-kvm" {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}); err == nil {
		t.Fatal("expected error for missing explicit qemu binary")
	}

	// RHEL / Rocky / AlmaLinux /usr/libexec/qemu-kvm fallback.
	bin, err = ResolveQEMUBinary("", "amd64", noLook, func(p string) (os.FileInfo, error) {
		if p == "/usr/libexec/qemu-kvm" {
			return nil, nil
		}
		return nil, os.ErrNotExist
	})
	if err != nil || bin != "/usr/libexec/qemu-kvm" {
		t.Fatalf("libexec fallback = %q, %v", bin, err)
	}

	// qemu-kvm in PATH fallback.
	bin, err = ResolveQEMUBinary("", "amd64", func(name string) (string, error) {
		if name == "qemu-kvm" {
			return "/usr/bin/qemu-kvm", nil
		}
		return "", errors.New("not found")
	}, noStat)
	if err != nil || bin != "/usr/bin/qemu-kvm" {
		t.Fatalf("qemu-kvm PATH fallback = %q, %v", bin, err)
	}

	// arm64 checks qemu-system-aarch64 first.
	bin, err = ResolveQEMUBinary("", "arm64", func(name string) (string, error) {
		if name == "qemu-system-aarch64" {
			return "/usr/bin/qemu-system-aarch64", nil
		}
		return "", errors.New("not found")
	}, noStat)
	if err != nil || bin != "/usr/bin/qemu-system-aarch64" {
		t.Fatalf("arm64 resolve = %q, %v", bin, err)
	}
}

func TestQEMUCreateMissingImageReturnsActionableError(t *testing.T) {
	stateDir := t.TempDir()
	drv := NewDriver(Config{
		StateDir:                     stateDir,
		DisableDefaultImagesFallback: true,
	})

	_, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:       "sb-no-img",
		StateDir: stateDir,
	})
	if !errors.Is(err, cri.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}
	if !strings.Contains(err.Error(), "compute cluster images") {
		t.Errorf("expected error to mention 'compute cluster images', got %v", err)
	}
}

func TestQEMUCreateResolvesDefaultImages(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kernel := filepath.Join(imagesDir, "vmlinux")
	qcow := filepath.Join(imagesDir, "qemu.qcow2")
	if err := os.WriteFile(kernel, []byte("\x7fELFkernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(qcow, []byte("qcow2-base"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Provide a stub qemu-img so the test does not depend on host packages.
	fakeBin := filepath.Join(root, "bin")
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\nout=\"\"\nfor a in \"$@\"; do out=\"$a\"; done\nprintf 'overlay' > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "qemu-img"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	drv := NewDriver(Config{StateDir: stateDir})
	for _, tc := range []struct {
		id  string
		ref string
	}{
		{"sb-img-empty", ""},
		{"sb-img-default", "default"},
		{"sb-img-alpine", "alpine"},
	} {
		if _, err := drv.Create(context.Background(), cri.SandboxConfig{
			ID:       tc.id,
			ImageRef: tc.ref,
			StateDir: stateDir,
		}); err != nil {
			t.Fatalf("Create(%s, ref=%q): %v", tc.id, tc.ref, err)
		}
		cfg, err := cri.LoadSandboxConfig(stateDir, tc.id)
		if err != nil {
			t.Fatalf("LoadSandboxConfig(%s): %v", tc.id, err)
		}
		if cfg.KernelPath != kernel {
			t.Errorf("%s KernelPath = %q, want %q", tc.id, cfg.KernelPath, kernel)
		}
		wantOverlay := filepath.Join(stateDir, "sandboxes", tc.id, "disk.qcow2")
		if cfg.RootfsPath != wantOverlay {
			t.Errorf("%s RootfsPath = %q, want %q", tc.id, cfg.RootfsPath, wantOverlay)
		}
	}
}
