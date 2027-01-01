package podman

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cni"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/pkg/model"
)

type recordedCall struct {
	bin   string
	args  []string
	stdin string
}

type mockRunner struct {
	mu    sync.Mutex
	calls []recordedCall
	fn    func(bin string, args []string, stdin string) (CommandResult, error)
}

func (m *mockRunner) Run(_ context.Context, bin string, args []string, stdin io.Reader) (CommandResult, error) {
	var in string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	m.mu.Lock()
	m.calls = append(m.calls, recordedCall{bin: bin, args: slices.Clone(args), stdin: in})
	fn := m.fn
	m.mu.Unlock()
	if fn != nil {
		return fn(bin, args, in)
	}
	return CommandResult{}, nil
}

type mockNetNS struct {
	mu          sync.Mutex
	attachCalls int
	detachCalls int
	lastSandbox string
	lastPID     int
	lastCfg     cri.NetworkAttachment
	lastDetach  string
	attachErr   error
}

func (m *mockNetNS) AttachToPID(_ context.Context, sandboxID string, pid int, netCfg cri.NetworkAttachment) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attachCalls++
	m.lastSandbox = sandboxID
	m.lastPID = pid
	m.lastCfg = netCfg
	if m.attachErr != nil {
		return "", m.attachErr
	}
	if netCfg.VethName != "" {
		return netCfg.VethName, nil
	}
	return HostVethName(sandboxID), nil
}

func (m *mockNetNS) Detach(_ context.Context, hostVeth string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.detachCalls++
	m.lastDetach = hostVeth
	return nil
}

func TestHostVethNameMatchesCNI(t *testing.T) {
	for _, id := range []string{"sb-1", "sbx_podman_demo", "  sb-trimmed  ", "a-very-long-sandbox-identifier-12345"} {
		if got, want := HostVethName(id), cni.VethName(id); got != want {
			t.Errorf("HostVethName(%q) = %q, want cni.VethName %q", id, got, want)
		}
		if len(HostVethName(id)) > 15 {
			t.Errorf("HostVethName(%q) exceeds IFNAMSIZ-1: %q", id, HostVethName(id))
		}
	}
}

func TestBuildCreateArgs(t *testing.T) {
	t.Run("default image when empty", func(t *testing.T) {
		args, err := BuildCreateArgs(cri.SandboxConfig{ID: "sb-default"}, CreateArgsOptions{})
		if err != nil {
			t.Fatalf("BuildCreateArgs: %v", err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, DefaultImageRef) {
			t.Errorf("expected default image %q in %v", DefaultImageRef, args)
		}
		if !strings.Contains(joined, "--entrypoint  -- "+DefaultImageRef+" /bin/sleep infinity") {
			t.Errorf("expected default sleep infinity command with -- separator in %q", joined)
		}
	})

	t.Run("selinux relabel enabled and disabled", func(t *testing.T) {
		cfg := cri.SandboxConfig{
			ID:       "sb-selinux",
			ImageRef: "docker.io/library/alpine:3.20",
			Volumes: []cri.VolumeMount{
				{HostPath: "/tmp/resolv.conf", MountPath: "/etc/resolv.conf", ReadOnly: true},
				{HostPath: "/srv/rw", MountPath: "/data", ReadOnly: false},
			},
		}

		argsOff, err := BuildCreateArgs(cfg, CreateArgsOptions{SELinuxRelabel: false})
		if err != nil {
			t.Fatalf("BuildCreateArgs (SELinux off): %v", err)
		}
		joinedOff := strings.Join(argsOff, " ")
		if strings.Contains(joinedOff, "relabel=shared") {
			t.Errorf("unexpected relabel=shared when SELinux disabled: %s", joinedOff)
		}

		argsOn, err := BuildCreateArgs(cfg, CreateArgsOptions{SELinuxRelabel: true})
		if err != nil {
			t.Fatalf("BuildCreateArgs (SELinux on): %v", err)
		}
		joinedOn := strings.Join(argsOn, " ")
		for _, want := range []string{
			"--mount type=bind,source=/tmp/resolv.conf,target=/etc/resolv.conf,readonly,relabel=shared",
			"--mount type=bind,source=/srv/rw,target=/data,relabel=shared",
		} {
			if !strings.Contains(joinedOn, want) {
				t.Errorf("SELinux args missing %q\nfull: %s", want, joinedOn)
			}
		}
	})

	t.Run("labels pquota cgroup env mounts and cmd", func(t *testing.T) {
		cfg := cri.SandboxConfig{
			ID:       "sb-full",
			Name:     "demo",
			ImageRef: "docker.io/library/debian:12",
			User:     "1000:1000",
			WorkDir:  "/work",
			Labels: map[string]string{
				LabelManaged:   "false", // must be ignored in favor of forced label
				LabelSandboxID: "evil",
				"app":          "web",
			},
			Resources: model.ResourceVector{MilliVCPU: 500, MemoryMB: 256, DiskMB: 1024},
			Env:       map[string]string{"KEY": "val; echo bad"},
			Cmd:       []string{"/bin/sh", "-c", "echo ok"},
		}

		args, err := BuildCreateArgs(cfg, CreateArgsOptions{
			SupportsDiskQuota: true,
			DefaultPidsLimit:  128,
			CgroupParent:      "compute.slice",
		})
		if err != nil {
			t.Fatalf("BuildCreateArgs: %v", err)
		}
		joined := strings.Join(args, " ")
		for _, want := range []string{
			"--cgroup-parent=compute.slice",
			"--label compute.managed=true",
			"--label compute.sandbox_id=sb-full",
			"--label app=web",
			"--cpus 0.5",
			"--memory 256m",
			"--pids-limit 128",
			"--storage-opt size=1024M",
			"--user 1000:1000",
			"--workdir /work",
			"--hostname demo",
			"docker.io/library/debian:12 /bin/sh -c echo ok",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("missing %q in %s", want, joined)
			}
		}
		if strings.Contains(joined, "compute.managed=false") || strings.Contains(joined, "compute.sandbox_id=evil") {
			t.Errorf("reserved labels should not be overridden: %s", joined)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		if _, err := BuildCreateArgs(cri.SandboxConfig{ID: "sb-env", Env: map[string]string{"BAD-KEY": "1"}}, CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
			t.Errorf("expected ErrInvalidConfig for bad env key, got %v", err)
		}
		if _, err := BuildCreateArgs(cri.SandboxConfig{ID: "sb-img", ImageRef: "alpine;rm"}, CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
			t.Errorf("expected ErrInvalidConfig for bad image ref, got %v", err)
		}
		if _, err := BuildCreateArgs(cri.SandboxConfig{ID: "sb-vol", Volumes: []cri.VolumeMount{{HostPath: "/a"}}}, CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
			t.Errorf("expected ErrInvalidConfig for incomplete mount, got %v", err)
		}
	})
}

func TestBuildExecArgs(t *testing.T) {
	if _, err := BuildExecArgs("", cri.ExecSpec{Command: "id"}, false); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for empty containerID, got %v", err)
	}
	if _, err := BuildExecArgs("cid", cri.ExecSpec{}, false); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for empty exec command, got %v", err)
	}
	if _, err := BuildExecArgs("cid", cri.ExecSpec{Command: "id", Env: map[string]string{"1BAD": "x"}}, false); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for invalid env key, got %v", err)
	}

	args, err := BuildExecArgs("cmp-1", cri.ExecSpec{
		Command: "echo hi",
		User:    "root",
		WorkDir: "/tmp",
		Env:     map[string]string{"A": "1"},
		Stdin:   []byte("in"),
		TTY:     false,
	}, false)
	if err != nil {
		t.Fatalf("BuildExecArgs: %v", err)
	}
	want := []string{"exec", "-i", "--user", "root", "--workdir", "/tmp", "-e", "A=1", "cmp-1", "/bin/sh", "-c", "echo hi"}
	if !slices.Equal(args, want) {
		t.Errorf("BuildExecArgs = %v, want %v", args, want)
	}
}

func TestDriverLifecycleWithMocks(t *testing.T) {
	stateDir := t.TempDir()
	runner := &mockRunner{}
	runner.fn = func(_ string, args []string, stdin string) (CommandResult, error) {
		if len(args) == 0 {
			return CommandResult{}, nil
		}
		switch args[0] {
		case "create":
			return CommandResult{Stdout: []byte("ctr-abc123\n")}, nil
		case "inspect":
			return CommandResult{Stdout: []byte(`[{"State":{"Status":"running","Running":true,"Paused":false,"Pid":777}}]`)}, nil
		case "exec":
			return CommandResult{Stdout: []byte("out:" + stdin), Stderr: []byte("err"), ExitCode: 7}, nil
		default:
			return CommandResult{}, nil
		}
	}
	netns := &mockNetNS{}

	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             runner,
		NetNS:              netns,
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return true },
	})

	h, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID: "sb-life-1",
		Network: cri.NetworkAttachment{
			BridgeName: "cmpbr-100",
			IP:         "10.100.0.2",
			CIDR:       "10.100.0.0/24",
			Gateway:    "10.100.0.1",
			MAC:        "02:00:0a:64:00:02",
			MTU:        1500,
			DNS:        []string{"10.100.0.1"},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if h.ContainerID != "ctr-abc123" {
		t.Fatalf("ContainerID = %q, want ctr-abc123", h.ContainerID)
	}

	// Verify resolv.conf was written and mounted with SELinux relabel=shared.
	resolvPath := filepath.Join(stateDir, "sandboxes", "sb-life-1", "resolv.conf")
	data, err := os.ReadFile(resolvPath)
	if err != nil || !strings.Contains(string(data), "nameserver 10.100.0.1") {
		t.Fatalf("resolv.conf missing or wrong: err=%v content=%q", err, string(data))
	}
	createCall := runner.calls[0]
	joinedCreate := strings.Join(createCall.args, " ")
	if !strings.Contains(joinedCreate, "target=/etc/resolv.conf,readonly,relabel=shared") {
		t.Errorf("expected SELinux relabel on resolv.conf mount, got: %s", joinedCreate)
	}
	if !strings.Contains(joinedCreate, DefaultImageRef) {
		t.Errorf("expected default image %q in create args: %s", DefaultImageRef, joinedCreate)
	}

	// Start should attach veth with deterministic cni.VethName and sandbox IP.
	if err := drv.Start(context.Background(), "sb-life-1"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if netns.attachCalls != 1 || netns.lastPID != 777 || netns.lastCfg.VethName != cni.VethName("sb-life-1") {
		t.Fatalf("unexpected NetNS attach: calls=%d pid=%d veth=%q want=%q",
			netns.attachCalls, netns.lastPID, netns.lastCfg.VethName, cni.VethName("sb-life-1"))
	}

	st, err := drv.Status(context.Background(), "sb-life-1")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != cri.StateRunning || st.PID != 777 {
		t.Errorf("Status = %+v, want running pid=777", st)
	}

	list, err := drv.List(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, err=%v", list, err)
	}

	res, err := drv.Exec(context.Background(), "sb-life-1", cri.ExecSpec{
		Cmd:   []string{"cat"},
		Stdin: []byte("hello"),
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 7 || string(res.Stdout) != "out:hello" || string(res.Stderr) != "err" {
		t.Errorf("Exec = %+v", res)
	}

	if err := drv.Pause(context.Background(), "sb-life-1"); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := drv.Resume(context.Background(), "sb-life-1"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := drv.Hibernate(context.Background(), "sb-life-1", t.TempDir()); !errors.Is(err, cri.ErrNotSupported) {
		t.Errorf("Hibernate err = %v, want ErrNotSupported", err)
	}
	if _, err := drv.Restore(context.Background(), cri.SandboxConfig{ID: "sb-life-1"}, t.TempDir()); !errors.Is(err, cri.ErrNotSupported) {
		t.Errorf("Restore err = %v, want ErrNotSupported", err)
	}

	if err := drv.Stop(context.Background(), "sb-life-1", 3*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if netns.detachCalls != 1 || netns.lastDetach != cni.VethName("sb-life-1") {
		t.Errorf("expected Detach(%q), got calls=%d last=%q", cni.VethName("sb-life-1"), netns.detachCalls, netns.lastDetach)
	}

	if err := drv.Delete(context.Background(), "sb-life-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sandboxes", "sb-life-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected sandbox dir deleted, stat err=%v", err)
	}
}

func TestDriverStartSkipsNetNSWithoutIPAndStopsOnAttachError(t *testing.T) {
	stateDir := t.TempDir()
	runner := &mockRunner{}
	runner.fn = func(_ string, args []string, _ string) (CommandResult, error) {
		if len(args) > 0 && args[0] == "create" {
			return CommandResult{Stdout: []byte("ctr-1\n")}, nil
		}
		if len(args) > 0 && args[0] == "inspect" {
			return CommandResult{Stdout: []byte(`[{"State":{"Running":true,"Pid":555}}]`)}, nil
		}
		return CommandResult{}, nil
	}
	netns := &mockNetNS{attachErr: errors.New("boom")}

	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             runner,
		NetNS:              netns,
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
	})

	// Bridge without IP must skip AttachToPID.
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:      "sb-no-ip",
		Network: cri.NetworkAttachment{BridgeName: "cmpbr-100"},
	}); err != nil {
		t.Fatalf("Create(no-ip): %v", err)
	}
	if err := drv.Start(context.Background(), "sb-no-ip"); err != nil {
		t.Fatalf("Start(no-ip): %v", err)
	}
	if netns.attachCalls != 0 {
		t.Fatalf("expected 0 AttachToPID calls when IP is empty, got %d", netns.attachCalls)
	}

	// Bridge with IP should call AttachToPID and stop container if attach fails.
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:      "sb-attach-fail",
		Network: cri.NetworkAttachment{BridgeName: "cmpbr-100", IP: "10.100.0.5"},
	}); err != nil {
		t.Fatalf("Create(attach-fail): %v", err)
	}
	err := drv.Start(context.Background(), "sb-attach-fail")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected attach error, got %v", err)
	}
	sawStop := false
	for _, c := range runner.calls {
		if len(c.args) >= 2 && c.args[0] == "stop" {
			sawStop = true
		}
	}
	if !sawStop {
		t.Errorf("expected container stop after NetNS attach failure, calls=%v", runner.calls)
	}
}

func TestCapabilitiesRespectsTimeoutAndKillsProcessGroup(t *testing.T) {
	// Write a stub script that mimics rootless podman spawning a descendant
	// (like catatonit) that holds stdout open past the caller's deadline.
	dir := t.TempDir()
	stub := filepath.Join(dir, "podman")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then\n  echo \"podman version 5.0.0\"\n  exit 0\nfi\n# Spawn a background child inheriting stdout and exit slowly.\nsleep 30 &\necho '{\"store\":{\"graphRoot\":\"/tmp/graph\"}}'\nwait\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	drv := NewDriver(Config{
		BinaryPath:    stub,
		StorageDir:    dir,
		ProbePQuotaFn: func(string) bool { return false },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	caps := drv.Capabilities(ctx)
	elapsed := time.Since(start)

	if !caps.Available {
		t.Fatalf("expected Available=true when --version succeeds and info times out, got %+v", caps)
	}
	if caps.Version != "podman version 5.0.0" {
		t.Errorf("Version = %q, want %q", caps.Version, "podman version 5.0.0")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Capabilities hung for %v, expected prompt return after context timeout", elapsed)
	}
}
