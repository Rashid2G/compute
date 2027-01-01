package cri_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/firecracker"
	"github.com/Rashid2G/compute/internal/cri/podman"
	"github.com/Rashid2G/compute/internal/cri/qemu"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestHandlePersistenceRoundTrip(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	want := &cri.Handle{
		SandboxID:   "sb-persist-01",
		Runtime:     model.RuntimeFirecracker,
		PID:         12345,
		VsockPath:   "/var/lib/compute/sandboxes/sb-persist-01/vsock.sock",
		APISockPath: "/var/lib/compute/sandboxes/sb-persist-01/fc.sock",
		CgroupPath:  "/sys/fs/cgroup/compute.slice/sandbox-sb-persist-01.scope",
		VsockCID:    1007,
		StateDir:    stateDir,
		State:       string(cri.StateRunning),
		CreatedAt:   now,
	}

	if err := cri.SaveHandle(stateDir, want); err != nil {
		t.Fatalf("SaveHandle: %v", err)
	}

	expectedPath := filepath.Join(stateDir, "sandboxes", "sb-persist-01", "handle.json")
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected handle.json at %s: %v", expectedPath, err)
	}

	got, err := cri.LoadHandle(stateDir, "sb-persist-01")
	if err != nil {
		t.Fatalf("LoadHandle: %v", err)
	}
	if got.SandboxID != want.SandboxID || got.Runtime != want.Runtime || got.PID != want.PID ||
		got.APISockPath != want.APISockPath || got.VsockPath != want.VsockPath || got.CgroupPath != want.CgroupPath {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	if err := cri.DeleteHandle(stateDir, "sb-persist-01"); err != nil {
		t.Fatalf("DeleteHandle: %v", err)
	}
	if _, err := cri.LoadHandle(stateDir, "sb-persist-01"); !errors.Is(err, cri.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestFirecrackerCapabilities(t *testing.T) {
	drv := firecracker.NewDriver(firecracker.Config{
		BinaryPath: "firecracker",
		LookPath:   func(string) (string, error) { return "/bin/true", nil },
		Stat:       func(string) (os.FileInfo, error) { return nil, nil },
	})

	caps := drv.Capabilities(context.Background())
	if caps.Name != model.RuntimeFirecracker {
		t.Errorf("Name = %q, want %q", caps.Name, model.RuntimeFirecracker)
	}
	if !caps.Available {
		t.Errorf("expected Available=true, details=%q", caps.Details)
	}
	if !caps.SupportsPause {
		t.Errorf("expected SupportsPause=true")
	}
	if !caps.SupportsHibernate {
		t.Errorf("expected SupportsHibernate=true")
	}
	if !caps.SupportsDiskQuota || !caps.SupportsSnapshots {
		t.Errorf("expected SupportsDiskQuota=true and SupportsSnapshots=true, got %+v", caps)
	}
}

func TestQEMUBuildArgs(t *testing.T) {
	cfg := cri.SandboxConfig{
		ID:         "sb-qemu-1",
		RootfsPath: "/var/lib/compute/images/ubuntu.qcow2",
		Resources: model.ResourceVector{
			MilliVCPU: 2000,
			MemoryMB:  1024,
		},
		Network: cri.NetworkAttachment{
			TapName: "cmptap-abc123",
			MAC:     "02:00:00:00:00:01",
		},
		Volumes: []cri.VolumeMount{
			{ID: "data", HostPath: "/var/lib/compute/vols/v1.img", MountPath: "/data", ReadOnly: false},
			{ID: "ro", HostPath: "/var/lib/compute/vols/v2.img", MountPath: "/ro", ReadOnly: true},
		},
	}

	args := qemu.BuildArgs(cfg, qemu.LaunchArgsOptions{
		Arch:        "amd64",
		UseKVM:      true,
		QMPSock:     "/tmp/qmp.sock",
		SerialSock:  "/tmp/serial.sock",
		PIDFile:     "/tmp/qemu.pid",
		SeedISOPath: "/tmp/cidata.iso",
		EnableVsock: true,
		VsockCID:    42,
	})
	joined := strings.Join(args, " ")

	mustContain := []string{
		"-enable-kvm",
		"-cpu host",
		"-smp 2",
		"-m 1024",
		"-device virtio-rng-pci",
		"-device virtio-balloon-pci",
		"-qmp unix:/tmp/qmp.sock,server=on,wait=off",
		"-netdev tap,id=net0,ifname=cmptap-abc123,script=no,downscript=no",
		"-device virtio-net-pci,netdev=net0,mac=02:00:00:00:00:01",
		"-drive file=/var/lib/compute/images/ubuntu.qcow2,format=qcow2,if=virtio,cache=writeback",
		"-drive file=/var/lib/compute/vols/v1.img,format=raw,if=virtio,readonly=off",
		"-drive file=/var/lib/compute/vols/v2.img,format=raw,if=virtio,readonly=on",
		"-drive file=/tmp/cidata.iso,media=cdrom,readonly=on,format=raw",
		"-device vhost-vsock-pci,guest-cid=42",
	}
	for _, want := range mustContain {
		if !strings.Contains(joined, want) {
			t.Errorf("QEMU args missing %q\nfull args: %s", want, joined)
		}
	}

	// Verify TCG fallback when KVM is disabled.
	tcgArgs := strings.Join(qemu.BuildArgs(cfg, qemu.LaunchArgsOptions{
		Arch:   "amd64",
		UseKVM: false,
	}), " ")
	if !strings.Contains(tcgArgs, "-accel tcg") || strings.Contains(tcgArgs, "-enable-kvm") {
		t.Errorf("expected TCG fallback args without -enable-kvm, got: %s", tcgArgs)
	}
}

func TestPodmanBuildCreateAndExecArgs(t *testing.T) {
	cfg := cri.SandboxConfig{
		ID:       "sb-pod-1",
		Name:     "devbox",
		ImageRef: "docker.io/library/ubuntu:24.04",
		User:     "1000:1000",
		WorkDir:  "/workspace",
		Resources: model.ResourceVector{
			MilliVCPU: 1500,
			MemoryMB:  512,
			DiskMB:    2048,
		},
		Env: map[string]string{
			"FOO": "bar; rm -rf /", // must remain a single argv element, never shell-interpolated
		},
		Volumes: []cri.VolumeMount{
			{ID: "vol1", HostPath: "/srv/data", MountPath: "/data", ReadOnly: true},
		},
	}

	// Without pquota: --storage-opt must NOT be present.
	argsNoQuota, err := podman.BuildCreateArgs(cfg, podman.CreateArgsOptions{
		SupportsDiskQuota: false,
		DefaultPidsLimit:  256,
	})
	if err != nil {
		t.Fatalf("BuildCreateArgs (no quota): %v", err)
	}
	joinedNoQuota := strings.Join(argsNoQuota, " ")
	for _, want := range []string{
		"--network none",
		"--user 1000:1000",
		"--cpus 1.5",
		"--memory 512m",
		"--pids-limit 256",
		"--mount type=bind,source=/srv/data,target=/data,readonly",
	} {
		if !strings.Contains(joinedNoQuota, want) {
			t.Errorf("podman args missing %q\nfull: %v", want, argsNoQuota)
		}
	}
	if strings.Contains(joinedNoQuota, "--storage-opt") {
		t.Errorf("unexpected --storage-opt when SupportsDiskQuota=false: %v", argsNoQuota)
	}

	// Verify env value with shell metacharacters is passed as a single literal arg element.
	foundEnv := false
	for i := 0; i < len(argsNoQuota)-1; i++ {
		if argsNoQuota[i] == "-e" && argsNoQuota[i+1] == "FOO=bar; rm -rf /" {
			foundEnv = true
			break
		}
	}
	if !foundEnv {
		t.Errorf("expected literal env arg FOO=bar; rm -rf / in %v", argsNoQuota)
	}

	// With pquota: --storage-opt size=2048M MUST be present.
	argsWithQuota, err := podman.BuildCreateArgs(cfg, podman.CreateArgsOptions{
		SupportsDiskQuota: true,
		DefaultPidsLimit:  256,
	})
	if err != nil {
		t.Fatalf("BuildCreateArgs (with quota): %v", err)
	}
	if !strings.Contains(strings.Join(argsWithQuota, " "), "--storage-opt size=2048M") {
		t.Errorf("expected --storage-opt size=2048M when SupportsDiskQuota=true, got %v", argsWithQuota)
	}

	// Verify invalid image ref with shell metacharacters is rejected.
	badCfg := cfg
	badCfg.ImageRef = "ubuntu:24.04; echo pwned"
	if _, err := podman.BuildCreateArgs(badCfg, podman.CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for unsafe image_ref, got %v", err)
	}

	// Verify BuildExecArgs honors User and Cmd without shell wrapping.
	execArgs, err := podman.BuildExecArgs("cmp-sb-pod-1", cri.ExecSpec{
		Cmd:     []string{"/usr/bin/env", "id"},
		User:    "compute",
		WorkDir: "/app",
		TTY:     true,
	}, true)
	if err != nil {
		t.Fatalf("BuildExecArgs: %v", err)
	}
	joinedExec := strings.Join(execArgs, " ")
	for _, want := range []string{"exec -i -t", "--user compute", "--workdir /app", "cmp-sb-pod-1 /usr/bin/env id"} {
		if !strings.Contains(joinedExec, want) {
			t.Errorf("exec args missing %q\nfull: %v", want, execArgs)
		}
	}
}

type fakePodmanRunner struct {
	version string
}

func (f fakePodmanRunner) Run(_ context.Context, _ string, args []string, _ io.Reader) (podman.CommandResult, error) {
	if len(args) > 0 && args[0] == "--version" {
		return podman.CommandResult{Stdout: []byte(f.version + "\n")}, nil
	}
	if len(args) > 0 && args[0] == "info" {
		return podman.CommandResult{Stdout: []byte(`{"store":{"graphRoot":"/var/lib/containers/storage"}}`)}, nil
	}
	return podman.CommandResult{}, nil
}

func TestRegistryCapabilityAggregation(t *testing.T) {
	reg := cri.NewRegistry()

	fcDrv := firecracker.NewDriver(firecracker.Config{
		LookPath: func(string) (string, error) { return "/bin/true", nil },
		Stat:     func(string) (os.FileInfo, error) { return nil, nil },
	})
	qemuDrv := qemu.NewDriver(qemu.Config{
		AllowTCGFallback: true,
		LookPath:         func(string) (string, error) { return "/bin/true", nil },
		Stat:             func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
	})
	podDrv := podman.NewDriver(podman.Config{
		Runner:        fakePodmanRunner{version: "podman version 5.0.0"},
		ProbePQuotaFn: func(string) bool { return false },
	})

	for _, rt := range []cri.Runtime{fcDrv, qemuDrv, podDrv} {
		if err := reg.Register(rt); err != nil {
			t.Fatalf("Register(%s): %v", rt.Kind(), err)
		}
	}

	if _, ok := reg.Get(model.RuntimeFirecracker); !ok {
		t.Fatal("expected firecracker in registry")
	}
	if _, ok := reg.Get(model.RuntimeQEMU); !ok {
		t.Fatal("expected qemu in registry")
	}
	if _, ok := reg.Get(model.RuntimePodman); !ok {
		t.Fatal("expected podman in registry")
	}

	probed := reg.ProbeAll(context.Background())
	if len(probed) != 3 {
		t.Fatalf("ProbeAll len = %d, want 3", len(probed))
	}

	if !probed[model.RuntimeFirecracker].SupportsPause || !probed[model.RuntimeFirecracker].SupportsHibernate {
		t.Errorf("firecracker caps mismatch: %+v", probed[model.RuntimeFirecracker])
	}
	if !probed[model.RuntimeQEMU].SupportsPause || !probed[model.RuntimeQEMU].SupportsHibernate {
		t.Errorf("qemu caps mismatch: %+v", probed[model.RuntimeQEMU])
	}
	if !probed[model.RuntimePodman].SupportsPause || probed[model.RuntimePodman].SupportsHibernate || probed[model.RuntimePodman].SupportsDiskQuota {
		t.Errorf("podman caps mismatch: %+v", probed[model.RuntimePodman])
	}

	// Verify Podman Hibernate explicitly returns ErrNotSupported.
	if err := podDrv.Hibernate(context.Background(), "sb-1", t.TempDir()); !errors.Is(err, cri.ErrNotSupported) {
		t.Errorf("podman Hibernate err = %v, want ErrNotSupported", err)
	}
}

func TestValidateSandboxIDRejectsWhitespace(t *testing.T) {
	for _, bad := range []string{"", " ", " sb-1", "sb-1 ", "\tsb-1\n", "../escape", "a..b"} {
		if err := cri.ValidateSandboxID(bad); !errors.Is(err, cri.ErrInvalidConfig) {
			t.Errorf("ValidateSandboxID(%q) = %v, want ErrInvalidConfig", bad, err)
		}
	}
	if err := cri.ValidateSandboxID("sb-valid_1.0"); err != nil {
		t.Errorf("ValidateSandboxID(valid) = %v", err)
	}
}

func TestConcurrentAtomicSaveHandleAndConfig(t *testing.T) {
	stateDir := t.TempDir()
	errCh := make(chan error, 16)
	for i := 0; i < 8; i++ {
		i := i
		go func() {
			errCh <- cri.SaveHandle(stateDir, &cri.Handle{
				SandboxID: "sb-race",
				Runtime:   model.RuntimeFirecracker,
				PID:       1000 + i,
			})
		}()
		go func() {
			errCh <- cri.SaveSandboxConfig(stateDir, cri.SandboxConfig{
				ID:       "sb-race",
				StateDir: stateDir,
			})
		}()
	}
	for i := 0; i < 16; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent save failed: %v", err)
		}
	}
	if _, err := cri.LoadHandle(stateDir, "sb-race"); err != nil {
		t.Fatalf("LoadHandle after concurrent writes: %v", err)
	}
	if _, err := cri.LoadSandboxConfig(stateDir, "sb-race"); err != nil {
		t.Fatalf("LoadSandboxConfig after concurrent writes: %v", err)
	}
}
