package firecracker

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/cri"
)

type binaryMockAgent struct {
	lastReq agent.Request
	resp    *agent.Response
}

func (m *binaryMockAgent) Ping(context.Context) error { return nil }
func (m *binaryMockAgent) Exec(_ context.Context, req agent.Request) (*agent.Response, error) {
	m.lastReq = req
	return m.resp, nil
}
func (m *binaryMockAgent) StartBinaryStreamSession(context.Context, agent.Request) (*agent.BinaryStreamSession, error) {
	return nil, nil
}
func (m *binaryMockAgent) Shutdown(context.Context) error { return nil }

func TestExecBinaryIORoundTrip(t *testing.T) {
	stateDir := t.TempDir()
	rawOut := []byte{0x00, 0x01, 0x02, 0xff, 0xfe, 0x80}
	rawErr := []byte{0xfe, 0xff, 0x00, 0x81}

	mockAgent := &binaryMockAgent{
		resp: &agent.Response{
			ExitCode:    0,
			StdoutBytes: rawOut,
			StderrBytes: rawErr,
		},
	}

	drv := NewDriver(Config{
		StateDir:         stateDir,
		DisableAgentWait: true,
		AgentClientFactory: func(string, int) AgentClient {
			return mockAgent
		},
	})

	kernel := filepath.Join(stateDir, "vmlinux")
	rootfs := filepath.Join(stateDir, "base.ext4")
	_ = os.WriteFile(kernel, []byte("kernel"), 0o644)
	_ = os.WriteFile(rootfs, []byte("rootfs"), 0o644)

	ctx := context.Background()
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID:         "sbx_fc_bin",
		KernelPath: kernel,
		RootfsPath: rootfs,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	res, err := drv.Exec(ctx, "sbx_fc_bin", cri.ExecSpec{
		Cmd: []string{"cat"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if !mockAgent.lastReq.Binary {
		t.Fatalf("expected agent.Request.Binary=true, got false")
	}
	if !bytes.Equal(res.Stdout, rawOut) {
		t.Fatalf("stdout mismatch: got %x, want %x", res.Stdout, rawOut)
	}
	if !bytes.Equal(res.Stderr, rawErr) {
		t.Fatalf("stderr mismatch: got %x, want %x", res.Stderr, rawErr)
	}
}

func TestCreateReusesPreStagedRootfs(t *testing.T) {
	stateDir := t.TempDir()
	kernel := filepath.Join(stateDir, "vmlinux")
	baseRootfs := filepath.Join(stateDir, "base.ext4")
	_ = os.WriteFile(kernel, []byte("kernel"), 0o644)
	_ = os.WriteFile(baseRootfs, []byte("FRESH-BASE-IMAGE"), 0o644)

	sbDir, err := cri.SandboxDir(stateDir, "sbx_fc_mig")
	if err != nil {
		t.Fatalf("SandboxDir: %v", err)
	}
	if err := os.MkdirAll(sbDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	migrated := []byte("MIGRATED-USER-STATE-DATA")
	stagedPath := filepath.Join(sbDir, "rootfs.ext4")
	if err := os.WriteFile(stagedPath, migrated, 0o640); err != nil {
		t.Fatalf("WriteFile staged rootfs: %v", err)
	}

	drv := NewDriver(Config{StateDir: stateDir})
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:         "sbx_fc_mig",
		KernelPath: kernel,
		RootfsPath: baseRootfs,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("ReadFile staged rootfs: %v", err)
	}
	if !bytes.Equal(got, migrated) {
		t.Fatalf("pre-staged rootfs was overwritten: got %q, want %q", got, migrated)
	}
	savedCfg, err := cri.LoadSandboxConfig(stateDir, "sbx_fc_mig")
	if err != nil {
		t.Fatalf("LoadSandboxConfig: %v", err)
	}
	if savedCfg.RootfsPath != stagedPath {
		t.Fatalf("saved RootfsPath = %q, want %q", savedCfg.RootfsPath, stagedPath)
	}
}
