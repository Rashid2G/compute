package podman

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/runtime"
)

type recordedCall struct {
	name  string
	args  []string
	stdin string
}

type fakeRunner struct {
	mu        sync.Mutex
	calls     []recordedCall
	runFn     func(ctx context.Context, spec CommandSpec) (CommandResult, error)
	consoleFn func(ctx context.Context, spec CommandSpec) (io.ReadWriteCloser, error)
}

func (f *fakeRunner) Run(ctx context.Context, spec CommandSpec) (CommandResult, error) {
	var stdinBytes []byte
	if spec.Stdin != nil {
		stdinBytes, _ = io.ReadAll(spec.Stdin)
		spec.Stdin = bytes.NewReader(stdinBytes)
	}
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		name:  spec.Name,
		args:  append([]string(nil), spec.Args...),
		stdin: string(stdinBytes),
	})
	f.mu.Unlock()
	if f.runFn != nil {
		return f.runFn(ctx, spec)
	}
	return CommandResult{}, nil
}

func (f *fakeRunner) StartInteractive(ctx context.Context, spec CommandSpec) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		name: spec.Name,
		args: append([]string(nil), spec.Args...),
	})
	f.mu.Unlock()
	if f.consoleFn != nil {
		return f.consoleFn(ctx, spec)
	}
	return &fakeRWC{}, nil
}

func (f *fakeRunner) hasCommand(prefix ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if len(c.args) >= len(prefix) && slices.Equal(c.args[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

type fakeRWC struct {
	buf    bytes.Buffer
	closed bool
}

func (r *fakeRWC) Read(p []byte) (int, error)  { return r.buf.Read(p) }
func (r *fakeRWC) Write(p []byte) (int, error) { return r.buf.Write(p) }
func (r *fakeRWC) Close() error                { r.closed = true; return nil }

type netnsCall struct {
	op       string
	sbID     string
	netCfg   runtime.NetAttachment
	hostVeth string
}

type fakeNetNS struct {
	calls     []netnsCall
	createFn  func(ctx context.Context, sbID string, netCfg runtime.NetAttachment) (string, string, error)
	cleanupFn func(ctx context.Context, sbID string, hostVeth string) error
}

func (m *fakeNetNS) CreateAndAttach(ctx context.Context, sandboxID string, netCfg runtime.NetAttachment) (string, string, error) {
	m.calls = append(m.calls, netnsCall{op: "create", sbID: sandboxID, netCfg: netCfg})
	if m.createFn != nil {
		return m.createFn(ctx, sandboxID, netCfg)
	}
	return NetNSPath(sandboxID), HostVethName(sandboxID), nil
}

func (m *fakeNetNS) Cleanup(ctx context.Context, sandboxID string, hostVeth string) error {
	m.calls = append(m.calls, netnsCall{op: "cleanup", sbID: sandboxID, hostVeth: hostVeth})
	if m.cleanupFn != nil {
		return m.cleanupFn(ctx, sandboxID, hostVeth)
	}
	return nil
}

func managedInspectJSON(id, sbID, status string, running, paused bool, pid int) []byte {
	labels := map[string]string{LabelManaged: "true"}
	if sbID != "" {
		labels[LabelSandboxID] = sbID
	}
	return inspectJSON(id, status, running, paused, pid, labels)
}

func inspectJSON(id, status string, running, paused bool, pid int, labels map[string]string) []byte {
	payload := []map[string]any{
		{
			"id": id,
			"state": map[string]any{
				"status":  status,
				"running": running,
				"paused":  paused,
				"pid":     pid,
			},
			"config": map[string]any{
				"labels": labels,
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestNamingAndNetConfig(t *testing.T) {
	sbID := "sb-1234567890-abcdef"
	short := ShortID(sbID)
	if len(short) != 7 {
		t.Fatalf("expected 7-char ShortID, got %q (len %d)", short, len(short))
	}
	if got := ShortID(sbID); got != short {
		t.Fatalf("ShortID not deterministic: %q != %q", got, short)
	}
	if hv := HostVethName(sbID); len(hv) > 15 || !strings.HasPrefix(hv, VethPrefix) {
		t.Fatalf("invalid host veth name %q (len %d)", hv, len(hv))
	}
	if pv := PeerTempName(sbID); len(pv) > 15 || !strings.HasPrefix(pv, PeerTempPrefix) {
		t.Fatalf("invalid peer temp name %q (len %d)", pv, len(pv))
	}
	if np := NetNSPath(sbID); !strings.HasPrefix(np, "/var/run/netns/cmp-") {
		t.Fatalf("unexpected netns path %q", np)
	}

	parsed, err := parseNetConfig(runtime.NetAttachment{
		BridgeName: "br-compute",
		CIDR:       "10.10.0.5/24",
		Gateway:    "10.10.0.1",
		MAC:        "02:aa:bb:cc:dd:ee",
		MTU:        1450,
	})
	if err != nil {
		t.Fatalf("parseNetConfig failed: %v", err)
	}
	if parsed.bridgeName != "br-compute" || parsed.ipNet.String() != "10.10.0.5/24" || parsed.gateway.String() != "10.10.0.1" || parsed.mtu != 1450 {
		t.Fatalf("unexpected parsed net config: %+v", parsed)
	}

	if _, err := parseNetConfig(runtime.NetAttachment{}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for empty bridge, got %v", err)
	}
	if _, err := parseNetConfig(runtime.NetAttachment{BridgeName: "br0", MAC: "bad-mac"}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for bad MAC, got %v", err)
	}
	if _, err := parseNetConfig(runtime.NetAttachment{BridgeName: "br0", CIDR: "fe80::1/64"}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for IPv6 CIDR, got %v", err)
	}
}

func TestProbeRootfulWithXFSPQuota(t *testing.T) {
	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if slices.Equal(spec.Args, []string{"--version"}) {
				return CommandResult{Stdout: []byte("podman version 5.2.0\n")}, nil
			}
			if slices.Equal(spec.Args, []string{"info", "--format", "json"}) {
				return CommandResult{Stdout: []byte(`{"host":{"security":{"rootless":false}},"store":{"graphRoot":"/var/lib/containers/storage"}}`)}, nil
			}
			return CommandResult{ExitCode: 1}, nil
		},
	}

	mounts := strings.Join([]string{
		"/dev/sda1 / ext4 rw,relatime 0 0",
		"/dev/nvme0n1 /var/lib/containers/storage xfs rw,relatime,attr2,inode64,prjquota 0 0",
	}, "\n")

	d := New(Config{
		Runner:  runner,
		GetEUID: func() int { return 0 },
		ReadFile: func(path string) ([]byte, error) {
			if path == "/proc/mounts" {
				return []byte(mounts), nil
			}
			return nil, os.ErrNotExist
		},
	})

	caps := d.Probe(context.Background())
	if !caps.Available || !caps.SupportsBridgeNet {
		t.Fatalf("expected available rootful capabilities, got %+v", caps)
	}
	if caps.Version != "podman version 5.2.0" {
		t.Fatalf("unexpected version %q", caps.Version)
	}
	if !caps.Features["rootful"] || caps.Features["rootless"] {
		t.Fatalf("unexpected rootful/rootless features: %+v", caps.Features)
	}
	if !caps.Features["xfs_pquota"] || !caps.Features["disk_quota_hard"] {
		t.Fatalf("expected xfs_pquota and disk_quota_hard true, got %+v", caps.Features)
	}
	if !caps.SupportsSuspend {
		t.Fatalf("expected SupportsSuspend true")
	}
}

func TestProbeRootfulWithoutXFSPQuota(t *testing.T) {
	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if slices.Equal(spec.Args, []string{"--version"}) {
				return CommandResult{Stdout: []byte("podman version 5.1.0\n")}, nil
			}
			return CommandResult{Stdout: []byte(`{"host":{"security":{"rootless":false}},"store":{"graphRoot":"/var/lib/containers/storage"}}`)}, nil
		},
	}

	mounts := "/dev/sda1 / xfs rw,relatime,noquota 0 0\n"
	d := New(Config{
		Runner:   runner,
		GetEUID:  func() int { return 0 },
		ReadFile: func(string) ([]byte, error) { return []byte(mounts), nil },
	})

	caps := d.Probe(context.Background())
	if !caps.Available || !caps.SupportsBridgeNet {
		t.Fatalf("expected available rootful caps, got %+v", caps)
	}
	if caps.Features["xfs_pquota"] || caps.Features["disk_quota_hard"] {
		t.Fatalf("expected xfs_pquota false on noquota xfs, got %+v", caps.Features)
	}
}

func TestProbeRootless(t *testing.T) {
	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if slices.Equal(spec.Args, []string{"--version"}) {
				return CommandResult{Stdout: []byte("podman version 5.2.0\n")}, nil
			}
			return CommandResult{Stdout: []byte(`{"host":{"security":{"rootless":true}},"store":{"graphRoot":"/home/user/.local/share/containers/storage"}}`)}, nil
		},
	}

	d := New(Config{
		Runner:   runner,
		GetEUID:  func() int { return 1000 },
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})

	caps := d.Probe(context.Background())
	if caps.Available {
		t.Fatalf("expected Available=false for rootless podman")
	}
	if caps.SupportsBridgeNet {
		t.Fatalf("expected SupportsBridgeNet=false for rootless podman")
	}
	if !caps.Features["rootless"] || caps.Features["rootful"] {
		t.Fatalf("unexpected features: %+v", caps.Features)
	}
	if !strings.Contains(strings.ToLower(caps.ReasonUnavailable), "rootless") {
		t.Fatalf("expected rootless reason, got %q", caps.ReasonUnavailable)
	}
}

func TestPrepareValidationAndPullPolicy(t *testing.T) {
	t.Run("rejects unsafe image and privileged", func(t *testing.T) {
		d := New(Config{Runner: &fakeRunner{}, NetNS: &fakeNetNS{}})
		for _, img := range []string{"", "alpine;rm -rf /", "alpine$(id)", "--privileged", "alpine linux"} {
			_, err := d.Prepare(context.Background(), runtime.SandboxSpec{ID: "sb1", Kind: runtime.KindPodman, Image: img})
			if !errors.Is(err, runtime.ErrInvalidSpec) {
				t.Fatalf("image %q: expected ErrInvalidSpec, got %v", img, err)
			}
		}

		_, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:       "sb1",
			Kind:     runtime.KindPodman,
			Image:    "docker.io/library/alpine:3.20",
			Metadata: map[string]string{"runtime_config": `{"privileged":true}`},
		})
		if !errors.Is(err, runtime.ErrInvalidSpec) {
			t.Fatalf("expected ErrInvalidSpec for privileged=true, got %v", err)
		}
	})

	t.Run("missing pulls only when absent", func(t *testing.T) {
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if slices.Equal(spec.Args[:2], []string{"image", "exists"}) {
					return CommandResult{ExitCode: 0}, nil
				}
				return CommandResult{}, nil
			},
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:    "sb1",
			Kind:  runtime.KindPodman,
			Image: "docker.io/library/alpine:3.20",
		}); err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if runner.hasCommand("pull") {
			t.Fatalf("expected no pull when image exists")
		}

		runner.calls = nil
		runner.runFn = func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if slices.Equal(spec.Args[:2], []string{"image", "exists"}) {
				return CommandResult{ExitCode: 1}, nil
			}
			return CommandResult{}, nil
		}
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:    "sb1",
			Kind:  runtime.KindPodman,
			Image: "docker.io/library/alpine:3.20",
		}); err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if !runner.hasCommand("pull", "docker.io/library/alpine:3.20") {
			t.Fatalf("expected pull when image missing, calls=%+v", runner.calls)
		}
	})

	t.Run("always pulls unconditionally", func(t *testing.T) {
		runner := &fakeRunner{}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:       "sb1",
			Kind:     runtime.KindPodman,
			Image:    "docker.io/library/alpine:3.20",
			Metadata: map[string]string{"runtime_config": `{"pull_policy":"always"}`},
		}); err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if !runner.hasCommand("pull", "docker.io/library/alpine:3.20") {
			t.Fatalf("expected unconditional pull, calls=%+v", runner.calls)
		}
	})

	t.Run("default base image builds when missing", func(t *testing.T) {
		runner := &fakeRunner{}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		runner.runFn = func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if len(spec.Args) >= 3 && spec.Args[0] == "image" && spec.Args[1] == "exists" {
				return CommandResult{ExitCode: 1}, nil
			}
			return CommandResult{}, nil
		}
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:    "sb-default",
			Kind:  runtime.KindPodman,
			Image: DefaultBaseImageRef,
		}); err != nil {
			t.Fatalf("Prepare default base image failed: %v", err)
		}
		if !runner.hasCommand("build", "-t", DefaultBaseImageRef) {
			t.Fatalf("expected podman build for default base image, calls=%+v", runner.calls)
		}
		if runner.hasCommand("pull", DefaultBaseImageRef) {
			t.Fatalf("did not expect podman pull for default base image, calls=%+v", runner.calls)
		}
	})

	t.Run("default base image reuses local build when present", func(t *testing.T) {
		runner := &fakeRunner{}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:    "sb-default-cached",
			Kind:  runtime.KindPodman,
			Image: DefaultBaseImageRef,
		}); err != nil {
			t.Fatalf("Prepare cached default base image failed: %v", err)
		}
		if runner.hasCommand("build", DefaultBaseImageRef) {
			t.Fatalf("did not expect podman build when default base image exists, calls=%+v", runner.calls)
		}
	})

	t.Run("default base containerfile includes openssh-server, compute user, and version label", func(t *testing.T) {
		if !strings.HasPrefix(defaultBaseContainerfile, "FROM docker.io/library/ubuntu:24.04\n") {
			t.Fatalf("expected fully-qualified FROM docker.io/library/ubuntu:24.04, got:\n%s", defaultBaseContainerfile)
		}
		for _, want := range []string{"openssh-server", "ssh-keygen -A", "useradd -m -s /bin/bash compute", "usermod -p '*' compute", "NOPASSWD:ALL", `LABEL compute.base_image.version="3"`} {
			if !strings.Contains(defaultBaseContainerfile, want) {
				t.Fatalf("expected defaultBaseContainerfile to contain %q", want)
			}
		}
	})

	t.Run("stale default base image without current version label triggers rebuild", func(t *testing.T) {
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if len(spec.Args) >= 2 && spec.Args[0] == "image" && spec.Args[1] == "exists" {
					return CommandResult{ExitCode: 0}, nil
				}
				if len(spec.Args) >= 2 && spec.Args[0] == "image" && spec.Args[1] == "inspect" {
					return CommandResult{Stdout: []byte(`[{"Labels":{}}]`)}, nil
				}
				return CommandResult{}, nil
			},
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:    "sb-stale-base",
			Kind:  runtime.KindPodman,
			Image: DefaultBaseImageRef,
		}); err != nil {
			t.Fatalf("Prepare stale base image failed: %v", err)
		}
		if !runner.hasCommand("build", "-t", DefaultBaseImageRef) {
			t.Fatalf("expected podman build for stale base image, calls=%+v", runner.calls)
		}
	})

	t.Run("concurrent default base image prepares serialize to a single build", func(t *testing.T) {
		var built atomic.Bool
		var buildCount atomic.Int32
		runner := &fakeRunner{}
		runner.runFn = func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if len(spec.Args) >= 3 && spec.Args[0] == "image" && spec.Args[1] == "exists" {
				if built.Load() {
					return CommandResult{ExitCode: 0}, nil
				}
				return CommandResult{ExitCode: 1}, nil
			}
			if len(spec.Args) >= 1 && spec.Args[0] == "build" {
				buildCount.Add(1)
				time.Sleep(40 * time.Millisecond)
				built.Store(true)
				return CommandResult{ExitCode: 0}, nil
			}
			return CommandResult{}, nil
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		const n = 10
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := d.Prepare(context.Background(), runtime.SandboxSpec{
					ID:    fmt.Sprintf("sb-concurrent-%d", idx),
					Kind:  runtime.KindPodman,
					Image: DefaultBaseImageRef,
				})
				if err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent Prepare failed: %v", err)
		}
		if got := buildCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 podman build across %d concurrent prepares, got %d", n, got)
		}
		if runner.hasCommand("pull", DefaultBaseImageRef) {
			t.Fatalf("did not expect podman pull for default base image")
		}
	})

	t.Run("non-default localhost image never pulls when missing", func(t *testing.T) {
		runner := &fakeRunner{}
		runner.runFn = func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if len(spec.Args) >= 3 && spec.Args[0] == "image" && spec.Args[1] == "exists" {
				return CommandResult{ExitCode: 1}, nil
			}
			return CommandResult{}, nil
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		for _, policy := range []string{"missing", "always", "never"} {
			_, err := d.Prepare(context.Background(), runtime.SandboxSpec{
				ID:       "sb-local-missing-" + policy,
				Kind:     runtime.KindPodman,
				Image:    "localhost/custom-app:v1",
				Metadata: map[string]string{metaRuntimeConfig: fmt.Sprintf(`{"pull_policy":%q}`, policy)},
			})
			if !errors.Is(err, runtime.ErrNotFound) {
				t.Fatalf("policy=%s: expected ErrNotFound for missing localhost image, got %v", policy, err)
			}
		}
		if runner.hasCommand("pull", "localhost/custom-app:v1") {
			t.Fatalf("did not expect podman pull for localhost/ image, calls=%+v", runner.calls)
		}
	})

	t.Run("non-default localhost image succeeds locally without pulling", func(t *testing.T) {
		runner := &fakeRunner{}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		for _, policy := range []string{"missing", "always", "never"} {
			if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
				ID:       "sb-local-present-" + policy,
				Kind:     runtime.KindPodman,
				Image:    "localhost/custom-app:v1",
				Metadata: map[string]string{metaRuntimeConfig: fmt.Sprintf(`{"pull_policy":%q}`, policy)},
			}); err != nil {
				t.Fatalf("policy=%s: Prepare local image failed: %v", policy, err)
			}
		}
		if runner.hasCommand("pull", "localhost/custom-app:v1") {
			t.Fatalf("did not expect podman pull for present localhost/ image, calls=%+v", runner.calls)
		}
	})

	t.Run("localhost registry with explicit port still pulls when missing", func(t *testing.T) {
		runner := &fakeRunner{}
		runner.runFn = func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if len(spec.Args) >= 3 && spec.Args[0] == "image" && spec.Args[1] == "exists" {
				return CommandResult{ExitCode: 1}, nil
			}
			return CommandResult{}, nil
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		if _, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:    "sb-local-registry",
			Kind:  runtime.KindPodman,
			Image: "localhost:5000/custom-app:v1",
		}); err != nil {
			t.Fatalf("Prepare localhost:5000 image failed: %v", err)
		}
		if !runner.hasCommand("pull", "localhost:5000/custom-app:v1") {
			t.Fatalf("expected podman pull for localhost:5000/ registry image, calls=%+v", runner.calls)
		}
	})
}

func TestStartArgsKeepaliveAndStorageOptGating(t *testing.T) {
	runWithPQuota := func(t *testing.T, withPQuota bool, rcJSON string) ([]string, *fakeNetNS) {
		t.Helper()
		mounts := "/dev/sda1 / ext4 rw 0 0\n"
		if withPQuota {
			mounts = "/dev/sda1 /var/lib/containers/storage xfs rw,pquota 0 0\n"
		}
		var runArgs []string
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				switch {
				case slices.Equal(spec.Args, []string{"--version"}):
					return CommandResult{Stdout: []byte("podman version 5.2.0\n")}, nil
				case slices.Equal(spec.Args, []string{"info", "--format", "json"}):
					return CommandResult{Stdout: []byte(`{"host":{"security":{"rootless":false}},"store":{"graphRoot":"/var/lib/containers/storage"}}`)}, nil
				case len(spec.Args) >= 2 && spec.Args[0] == "image" && spec.Args[1] == "exists":
					return CommandResult{ExitCode: 0}, nil
				case len(spec.Args) >= 1 && spec.Args[0] == "run":
					runArgs = append([]string(nil), spec.Args...)
					return CommandResult{Stdout: []byte("cid-abc123\n")}, nil
				case len(spec.Args) >= 1 && spec.Args[0] == "inspect":
					return CommandResult{Stdout: managedInspectJSON("cid-abc123", "sb-42", "running", true, false, 9876)}, nil
				}
				return CommandResult{}, nil
			},
		}
		ns := &fakeNetNS{}
		d := New(Config{
			Runner:   runner,
			NetNS:    ns,
			GetEUID:  func() int { return 0 },
			ReadFile: func(string) ([]byte, error) { return []byte(mounts), nil },
		})
		_ = d.Probe(context.Background())

		meta := map[string]string{}
		if rcJSON != "" {
			meta["runtime_config"] = rcJSON
		}
		prep, err := d.Prepare(context.Background(), runtime.SandboxSpec{
			ID:         "sb-42",
			Name:       "My Sandbox",
			Kind:       runtime.KindPodman,
			Image:      "docker.io/library/ubuntu:24.04",
			VCPUs:      2,
			MemoryMB:   1024,
			DiskSizeMB: 4096,
			Labels:     map[string]string{LabelManaged: "false", LabelSandboxID: "evil", "team": "core"},
			Metadata:   meta,
		})
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}

		handle, err := d.Start(context.Background(), prep, &runtime.NetAttachment{
			BridgeName: "br-compute",
			CIDR:       "10.20.0.10/24",
			Gateway:    "10.20.0.1",
			DNSServers: []string{"1.1.1.1"},
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if handle.RuntimeID != "cid-abc123" || handle.PID != 9876 {
			t.Fatalf("unexpected handle: %+v", handle)
		}
		return runArgs, ns
	}

	t.Run("default keepalive and xfs pquota enabled", func(t *testing.T) {
		args, ns := runWithPQuota(t, true, `{"workdir":"/workspace","user":"1000:1000","env":{"B":"2","A":"1"},"pids_limit":256,"mounts":[{"source":"/host/data","target":"/data","read_only":true}]}`)
		if len(ns.calls) != 1 || ns.calls[0].op != "create" {
			t.Fatalf("expected single netns create call, got %+v", ns.calls)
		}

		joined := strings.Join(args, " ")
		for _, want := range []string{
			"run -d --name cmp-sb-42",
			"--label compute.managed=true",
			"--label compute.sandbox_id=sb-42",
			"--label team=core",
			"--cgroup-parent=/compute.slice",
			"--cpus=2",
			"--memory=1024m",
			"--pids-limit=256",
			"--network=ns:" + NetNSPath("sb-42"),
			"--hostname my-sandbox",
			"--dns 1.1.1.1",
			"--storage-opt size=4096M",
			"--workdir /workspace",
			"--user 1000:1000",
			"-e A=1 -e B=2",
			"--mount type=bind,source=/host/data,target=/data,readonly",
			"docker.io/library/ubuntu:24.04 /bin/sh -c " + defaultKeepaliveScript,
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected run args to contain %q\ngot: %s", want, joined)
			}
		}
		if strings.Contains(joined, "compute.managed=false") || strings.Contains(joined, "compute.sandbox_id=evil") {
			t.Fatalf("ownership labels were overridden: %s", joined)
		}
	})

	t.Run("custom cmd omits keepalive and omits storage-opt without pquota", func(t *testing.T) {
		args, _ := runWithPQuota(t, false, `{"cmd":["/bin/sh","-c","echo hi"],"entrypoint":["/usr/bin/env"]}`)
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--storage-opt") {
			t.Fatalf("storage-opt must be omitted without xfs_pquota: %s", joined)
		}
		if strings.Contains(joined, "sleep infinity") {
			t.Fatalf("keepalive must not be appended when cmd/entrypoint specified: %s", joined)
		}
		if !strings.Contains(joined, "--entrypoint /usr/bin/env docker.io/library/ubuntu:24.04 /bin/sh -c echo hi") {
			t.Fatalf("unexpected entrypoint/cmd ordering: %s", joined)
		}
	})
}

func TestStartNoBridgeAndNetNSRollbackOnRunFailure(t *testing.T) {
	t.Run("no bridge uses --network=none", func(t *testing.T) {
		var runArgs []string
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if len(spec.Args) >= 2 && spec.Args[0] == "image" {
					return CommandResult{ExitCode: 0}, nil
				}
				if spec.Args[0] == "run" {
					runArgs = spec.Args
					return CommandResult{Stdout: []byte("cid-airgap\n")}, nil
				}
				return CommandResult{Stdout: managedInspectJSON("cid-airgap", "sb-air", "running", true, false, 11)}, nil
			},
		}
		ns := &fakeNetNS{}
		d := New(Config{Runner: runner, NetNS: ns})
		prep, err := d.Prepare(context.Background(), runtime.SandboxSpec{ID: "sb-air", Image: "alpine:3.20"})
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if _, err := d.Start(context.Background(), prep, nil); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if len(ns.calls) != 0 {
			t.Fatalf("expected no netns calls without bridge, got %+v", ns.calls)
		}
		if !slices.Contains(runArgs, "--network=none") {
			t.Fatalf("expected --network=none, got %v", runArgs)
		}
	})

	t.Run("podman run failure rolls back netns", func(t *testing.T) {
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if len(spec.Args) >= 2 && spec.Args[0] == "image" {
					return CommandResult{ExitCode: 0}, nil
				}
				if spec.Args[0] == "run" {
					return CommandResult{ExitCode: 125, Stderr: []byte("boom")}, nil
				}
				return CommandResult{}, nil
			},
		}
		ns := &fakeNetNS{}
		d := New(Config{Runner: runner, NetNS: ns})
		prep, err := d.Prepare(context.Background(), runtime.SandboxSpec{ID: "sb-fail", Image: "alpine:3.20"})
		if err != nil {
			t.Fatalf("Prepare failed: %v", err)
		}
		if _, err := d.Start(context.Background(), prep, &runtime.NetAttachment{BridgeName: "br0"}); err == nil {
			t.Fatalf("expected Start error")
		}
		if len(ns.calls) != 2 || ns.calls[0].op != "create" || ns.calls[1].op != "cleanup" {
			t.Fatalf("expected create then cleanup rollback, got %+v", ns.calls)
		}
		if ns.calls[1].hostVeth != HostVethName("sb-fail") {
			t.Fatalf("unexpected rollback hostVeth %q", ns.calls[1].hostVeth)
		}
	})
}

func TestOwnershipGuardOnStopDeleteStatusExecConsole(t *testing.T) {
	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if spec.Args[0] == "inspect" {
				return CommandResult{Stdout: inspectJSON("user-cid", "running", true, false, 42, map[string]string{"owner": "user"})}, nil
			}
			return CommandResult{}, nil
		},
	}
	ns := &fakeNetNS{}
	d := New(Config{Runner: runner, NetNS: ns})
	inst := &runtime.SandboxInstance{
		ID:     "user-sb",
		Kind:   runtime.KindPodman,
		Handle: runtime.RuntimeHandle{RuntimeID: "user-cid"},
	}

	if err := d.Stop(context.Background(), inst, 5*time.Second); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged error on Stop, got %v", err)
	}
	if err := d.Delete(context.Background(), inst); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged error on Delete, got %v", err)
	}
	if _, err := d.Status(context.Background(), inst); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged error on Status, got %v", err)
	}
	if _, err := d.Exec(context.Background(), inst, runtime.ExecRequest{Command: []string{"id"}}); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged error on Exec, got %v", err)
	}
	if _, err := d.OpenConsole(context.Background(), inst, runtime.ConsoleOpts{}); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged error on OpenConsole, got %v", err)
	}
	if _, err := d.ExportTemplate(context.Background(), inst, runtime.ExportDest{OutputPath: filepath.Join(t.TempDir(), "out.tar")}); err == nil || !strings.Contains(err.Error(), "unmanaged") {
		t.Fatalf("expected unmanaged error on ExportTemplate, got %v", err)
	}

	for _, forbidden := range []string{"stop", "kill", "rm", "exec", "attach", "commit", "save"} {
		if runner.hasCommand(forbidden) {
			t.Fatalf("must not invoke %q on unmanaged container; calls=%+v", forbidden, runner.calls)
		}
	}
}

func TestStopAndDeleteManagedAndMissing(t *testing.T) {
	t.Run("stop graceful and force", func(t *testing.T) {
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if spec.Args[0] == "inspect" {
					return CommandResult{Stdout: managedInspectJSON("cid-1", "sb-1", "running", true, false, 100)}, nil
				}
				return CommandResult{}, nil
			},
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		inst := &runtime.SandboxInstance{ID: "sb-1", Handle: runtime.RuntimeHandle{RuntimeID: "cid-1"}}

		if err := d.Stop(context.Background(), inst, 7*time.Second); err != nil {
			t.Fatalf("Stop failed: %v", err)
		}
		if !runner.hasCommand("stop", "-t", "7", "cid-1") {
			t.Fatalf("expected stop -t 7 cid-1, calls=%+v", runner.calls)
		}

		runner.calls = nil
		inst.Metadata = map[string]string{"force": "true"}
		if err := d.Stop(context.Background(), inst, 7*time.Second); err != nil {
			t.Fatalf("force Stop failed: %v", err)
		}
		if !runner.hasCommand("kill", "cid-1") {
			t.Fatalf("expected kill cid-1, calls=%+v", runner.calls)
		}
	})

	t.Run("delete always cleans netns even on rm failure or missing", func(t *testing.T) {
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				if spec.Args[0] == "inspect" {
					return CommandResult{Stdout: managedInspectJSON("cid-2", "sb-2", "exited", false, false, 0)}, nil
				}
				if spec.Args[0] == "rm" {
					return CommandResult{ExitCode: 1, Stderr: []byte("rm failed")}, nil
				}
				return CommandResult{}, nil
			},
		}
		ns := &fakeNetNS{}
		d := New(Config{Runner: runner, NetNS: ns})
		inst := &runtime.SandboxInstance{ID: "sb-2", Handle: runtime.RuntimeHandle{RuntimeID: "cid-2"}}

		if err := d.Delete(context.Background(), inst); err == nil {
			t.Fatalf("expected rm error from Delete")
		}
		if len(ns.calls) != 1 || ns.calls[0].op != "cleanup" {
			t.Fatalf("expected netns cleanup on rm failure, got %+v", ns.calls)
		}

		// Missing container still cleans up netns and returns nil.
		ns.calls = nil
		runner.runFn = func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{ExitCode: 125, Stderr: []byte("Error: no such container")}, nil
		}
		if err := d.Delete(context.Background(), inst); err != nil {
			t.Fatalf("expected nil on deleting missing container, got %v", err)
		}
		if len(ns.calls) != 1 || ns.calls[0].op != "cleanup" {
			t.Fatalf("expected netns cleanup for missing container, got %+v", ns.calls)
		}
	})
}

func TestReconcileIgnoresNonManagedAndReportsDrift(t *testing.T) {
	psJSON, _ := json.Marshal([]map[string]any{
		{
			"id":     "cid-run",
			"names":  []string{"cmp-sb-run"},
			"state":  "running",
			"status": "Up 5m",
			"pid":    111,
			"labels": map[string]string{LabelManaged: "true", LabelSandboxID: "sb-run"},
		},
		{
			"id":     "cid-stop",
			"names":  []string{"cmp-sb-stop"},
			"state":  "exited",
			"status": "Exited (0)",
			"pid":    0,
			"labels": map[string]string{LabelManaged: "true", LabelSandboxID: "sb-stop"},
		},
		{
			"id":     "cid-orphan",
			"names":  []string{"cmp-sb-orphan"},
			"state":  "paused",
			"status": "Paused",
			"pid":    222,
			"labels": map[string]string{LabelManaged: "true", LabelSandboxID: "sb-orphan"},
		},
		{
			"id":     "cid-user",
			"names":  []string{"my-postgres"},
			"state":  "running",
			"status": "Up 1h",
			"pid":    333,
			"labels": map[string]string{"app": "postgres"},
		},
	})

	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			return CommandResult{Stdout: psJSON}, nil
		},
	}
	d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})

	known := []runtime.SandboxInstance{
		{ID: "sb-run", Kind: runtime.KindPodman},
		{ID: "sb-stop", Kind: runtime.KindPodman},
		{ID: "sb-missing", Kind: runtime.KindPodman},
		{ID: "fc-other", Kind: runtime.KindFirecracker},
	}
	events, err := d.Reconcile(context.Background(), known)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if !runner.hasCommand("ps", "-a", "--filter", "label="+LabelManaged+"=true", "--format", "json") {
		t.Fatalf("expected managed label filter in ps call, calls=%+v", runner.calls)
	}

	got := map[string]string{}
	for _, ev := range events {
		if ev.SandboxID == "my-postgres" || ev.SandboxID == "fc-other" {
			t.Fatalf("unexpected event for non-managed/other-runtime sandbox: %+v", ev)
		}
		got[ev.SandboxID] = ev.Action
	}
	want := map[string]string{
		"sb-run":     "none",
		"sb-stop":    "mark_stopped",
		"sb-missing": "missing",
		"sb-orphan":  "orphan",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reconcile actions mismatch:\ngot:  %v\nwant: %v", got, want)
	}
}

func TestExecAndOpenConsole(t *testing.T) {
	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			if spec.Args[0] == "inspect" {
				return CommandResult{Stdout: managedInspectJSON("cid-ex", "sb-ex", "running", true, false, 55)}, nil
			}
			if spec.Args[0] == "exec" {
				return CommandResult{Stdout: []byte("hello\n"), Stderr: []byte("warn\n"), ExitCode: 7}, nil
			}
			return CommandResult{}, nil
		},
	}
	d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
	inst := &runtime.SandboxInstance{ID: "sb-ex", Handle: runtime.RuntimeHandle{RuntimeID: "cid-ex"}}

	res, err := d.Exec(context.Background(), inst, runtime.ExecRequest{
		Command: []string{"sh", "-c", "cat"},
		WorkDir: "/app",
		Env:     map[string]string{"Z": "9", "A": "1"},
		Stdin:   []byte("payload"),
	})
	if err != nil {
		t.Fatalf("Exec returned unexpected error: %v", err)
	}
	if res.ExitCode != 7 || string(res.Stdout) != "hello\n" || string(res.Stderr) != "warn\n" {
		t.Fatalf("unexpected exec result: %+v", res)
	}
	execCall := runner.calls[len(runner.calls)-1]
	wantArgs := []string{"exec", "-i", "-w", "/app", "-e", "A=1", "-e", "Z=9", "cid-ex", "sh", "-c", "cat"}
	if !slices.Equal(execCall.args, wantArgs) || execCall.stdin != "payload" {
		t.Fatalf("unexpected exec call: args=%v stdin=%q", execCall.args, execCall.stdin)
	}

	rwc, err := d.OpenConsole(context.Background(), inst, runtime.ConsoleOpts{})
	if err != nil {
		t.Fatalf("OpenConsole failed: %v", err)
	}
	_ = rwc.Close()
	if !runner.hasCommand("exec", "-it", "cid-ex", "/bin/sh") {
		t.Fatalf("expected exec -it /bin/sh, calls=%+v", runner.calls)
	}

	inst.Metadata = map[string]string{"console_mode": "attach"}
	rwc2, err := d.OpenConsole(context.Background(), inst, runtime.ConsoleOpts{})
	if err != nil {
		t.Fatalf("OpenConsole attach failed: %v", err)
	}
	_ = rwc2.Close()
	if !runner.hasCommand("attach", "cid-ex") {
		t.Fatalf("expected attach cid-ex, calls=%+v", runner.calls)
	}
}

func TestExportTemplateAndSuspendResume(t *testing.T) {
	t.Run("refuses running container", func(t *testing.T) {
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				return CommandResult{Stdout: managedInspectJSON("cid-exp", "sb-exp", "running", true, false, 77)}, nil
			},
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		inst := &runtime.SandboxInstance{ID: "sb-exp", Handle: runtime.RuntimeHandle{RuntimeID: "cid-exp"}}
		_, err := d.ExportTemplate(context.Background(), inst, runtime.ExportDest{OutputPath: filepath.Join(t.TempDir(), "tpl.tar")})
		if !errors.Is(err, runtime.ErrInvalidSpec) {
			t.Fatalf("expected ErrInvalidSpec for running container export, got %v", err)
		}
		if runner.hasCommand("commit") || runner.hasCommand("save") {
			t.Fatalf("must not commit/save running container")
		}
	})

	t.Run("commits stopped container and hashes archive", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "nested", "template.tar")
		archiveContent := []byte("fake-oci-archive-bytes")
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[0] {
				case "inspect":
					return CommandResult{Stdout: managedInspectJSON("cid-exp", "sb-exp", "exited", false, false, 0)}, nil
				case "commit":
					return CommandResult{Stdout: []byte("img-sha\n")}, nil
				case "save":
					if err := os.WriteFile(outPath, archiveContent, 0o644); err != nil {
						return CommandResult{}, err
					}
					return CommandResult{}, nil
				}
				return CommandResult{}, nil
			},
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		inst := &runtime.SandboxInstance{ID: "sb-exp", Handle: runtime.RuntimeHandle{RuntimeID: "cid-exp"}}

		res, err := d.ExportTemplate(context.Background(), inst, runtime.ExportDest{
			OutputPath: outPath,
			Name:       "compute-tpl/sb-exp:v1",
			Format:     "oci-archive",
		})
		if err != nil {
			t.Fatalf("ExportTemplate failed: %v", err)
		}
		sum := sha256.Sum256(archiveContent)
		wantDigest := fmt.Sprintf("sha256:%s", hex.EncodeToString(sum[:]))
		if res.Digest != wantDigest || res.SizeBytes != int64(len(archiveContent)) || res.Format != "oci-archive" || res.Path != outPath {
			t.Fatalf("unexpected export result: %+v (want digest %s)", res, wantDigest)
		}
		if !runner.hasCommand("commit", "cid-exp", "compute-tpl/sb-exp:v1") {
			t.Fatalf("expected commit call, calls=%+v", runner.calls)
		}
		if !runner.hasCommand("save", "-o", outPath, "--format", "oci-archive", "compute-tpl/sb-exp:v1") {
			t.Fatalf("expected save call, calls=%+v", runner.calls)
		}
	})

	t.Run("suspend and resume pause and unpause managed container", func(t *testing.T) {
		paused := false
		runner := &fakeRunner{
			runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
				switch spec.Args[0] {
				case "inspect":
					if paused {
						return CommandResult{Stdout: managedInspectJSON("cid-1", "sb-1", "paused", false, true, 99)}, nil
					}
					return CommandResult{Stdout: managedInspectJSON("cid-1", "sb-1", "running", true, false, 99)}, nil
				case "pause":
					paused = true
					return CommandResult{}, nil
				case "unpause":
					paused = false
					return CommandResult{}, nil
				}
				return CommandResult{}, nil
			},
		}
		d := New(Config{Runner: runner, NetNS: &fakeNetNS{}})
		if _, err := d.Suspend(context.Background(), &runtime.SandboxInstance{ID: "sb-1"}, runtime.SuspendDest{}); err != nil {
			t.Fatalf("Suspend failed: %v", err)
		}
		if !runner.hasCommand("pause", ContainerName("sb-1")) {
			t.Fatalf("expected podman pause call, calls=%+v", runner.calls)
		}
		handle, err := d.Resume(context.Background(), runtime.SandboxSpec{ID: "sb-1"}, runtime.SuspendDest{}, nil)
		if err != nil {
			t.Fatalf("Resume failed: %v", err)
		}
		if !runner.hasCommand("unpause", ContainerName("sb-1")) {
			t.Fatalf("expected podman unpause call, calls=%+v", runner.calls)
		}
		if handle.RuntimeID != "cid-1" || handle.PID != 99 {
			t.Fatalf("unexpected resume handle: %+v", handle)
		}
	})
}

func TestDriverStart_CgroupfsNormalizationAndStringCmd(t *testing.T) {
	var runArgs []string
	runner := &fakeRunner{
		runFn: func(_ context.Context, spec CommandSpec) (CommandResult, error) {
			switch spec.Args[0] {
			case "info":
				return CommandResult{Stdout: []byte(`{"host":{"cgroupManager":"cgroupfs","security":{"rootless":false}},"store":{"graphRoot":"/var/lib/compute/containers/storage"}}`)}, nil
			case "run":
				runArgs = append([]string(nil), spec.Args...)
				return CommandResult{Stdout: []byte("cid-cgfs\n")}, nil
			case "inspect":
				return CommandResult{Stdout: managedInspectJSON("cid-cgfs", "sb-cgfs", "running", true, false, 4321)}, nil
			}
			return CommandResult{}, nil
		},
	}

	// Do NOT call Probe before Start — verify lazy ensureHostInfo detects cgroupfs
	// and normalizes /compute.slice -> /compute, and accepts string runtime_config.cmd.
	d := New(Config{
		Runner:  runner,
		NetNS:   &fakeNetNS{},
		GetEUID: func() int { return 0 },
	})
	prep := &runtime.PreparedSandbox{
		ID:   "sb-cgfs",
		Kind: runtime.KindPodman,
		Metadata: map[string]string{
			metaImage:         "ubuntu:24.04",
			metaRuntimeConfig: `{"cmd":"echo hello && sleep 60"}`,
		},
	}
	handle, err := d.Start(context.Background(), prep, nil)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if handle.RuntimeID != "cid-cgfs" || handle.PID != 4321 {
		t.Fatalf("unexpected handle: %+v", handle)
	}
	joined := strings.Join(runArgs, " ")
	if !strings.Contains(joined, "--cgroup-parent=/compute ") && !strings.HasSuffix(joined, "--cgroup-parent=/compute") {
		t.Fatalf("expected cgroupfs-normalized --cgroup-parent=/compute, got: %s", joined)
	}
	if strings.Contains(joined, ".slice") {
		t.Fatalf("cgroupfs run args must not pass a .slice parent: %s", joined)
	}
	if !strings.Contains(joined, "ubuntu:24.04 /bin/sh -c echo hello && sleep 60") {
		t.Fatalf("expected normalized string cmd in run args, got: %s", joined)
	}
}
