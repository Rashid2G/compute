package qemu

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/cri"
)

type binaryMockQEMUAgent struct {
	lastReq agent.Request
	resp    *agent.Response
}

func (m *binaryMockQEMUAgent) Ping(context.Context) error { return nil }
func (m *binaryMockQEMUAgent) Exec(_ context.Context, req agent.Request) (*agent.Response, error) {
	m.lastReq = req
	return m.resp, nil
}
func (m *binaryMockQEMUAgent) StartBinaryStreamSession(context.Context, agent.Request) (*agent.BinaryStreamSession, error) {
	return nil, nil
}
func (m *binaryMockQEMUAgent) Shutdown(context.Context) error { return nil }

func TestExecBinaryIORoundTrip(t *testing.T) {
	stateDir := t.TempDir()
	rawOut := []byte{0x00, 0x01, 0x02, 0xff, 0xfe, 0x80}
	rawErr := []byte{0xfe, 0xff, 0x00, 0x81}

	mockAgent := &binaryMockQEMUAgent{
		resp: &agent.Response{
			ExitCode:    0,
			StdoutBytes: rawOut,
			StderrBytes: rawErr,
		},
	}

	drv := NewDriver(Config{
		StateDir:                     stateDir,
		DisableAgentWait:             true,
		DisableDefaultImagesFallback: true,
		AgentClientFactory: func(uint32, uint32) AgentClient {
			return mockAgent
		},
	})

	sbDir, err := cri.SandboxDir(stateDir, "sbx_qemu_bin")
	if err != nil {
		t.Fatalf("SandboxDir: %v", err)
	}
	if err := os.MkdirAll(sbDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	diskPath := filepath.Join(sbDir, "disk.qcow2")
	_ = os.WriteFile(diskPath, []byte{'Q', 'F', 'I', 0xfb, 0x00, 0x00, 0x00, 0x03}, 0o640)

	ctx := context.Background()
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID:         "sbx_qemu_bin",
		RootfsPath: diskPath,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	res, err := drv.Exec(ctx, "sbx_qemu_bin", cri.ExecSpec{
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

func TestCreateReusesPreStagedDisk(t *testing.T) {
	stateDir := t.TempDir()
	baseImg := filepath.Join(stateDir, "base.qcow2")
	_ = os.WriteFile(baseImg, []byte("FRESH-BASE-QCOW2"), 0o644)

	sbDir, err := cri.SandboxDir(stateDir, "sbx_qemu_mig")
	if err != nil {
		t.Fatalf("SandboxDir: %v", err)
	}
	if err := os.MkdirAll(sbDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	migrated := []byte{'Q', 'F', 'I', 0xfb, 'M', 'I', 'G', 'R', 'A', 'T', 'E', 'D'}
	stagedPath := filepath.Join(sbDir, "disk.qcow2")
	if err := os.WriteFile(stagedPath, migrated, 0o640); err != nil {
		t.Fatalf("WriteFile staged disk: %v", err)
	}

	drv := NewDriver(Config{
		StateDir:                     stateDir,
		DisableDefaultImagesFallback: true,
	})
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:         "sbx_qemu_mig",
		RootfsPath: baseImg,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("ReadFile staged disk: %v", err)
	}
	if !bytes.Equal(got, migrated) {
		t.Fatalf("pre-staged disk.qcow2 was overwritten: got %q, want %q", got, migrated)
	}
	savedCfg, err := cri.LoadSandboxConfig(stateDir, "sbx_qemu_mig")
	if err != nil {
		t.Fatalf("LoadSandboxConfig: %v", err)
	}
	if savedCfg.RootfsPath != stagedPath {
		t.Fatalf("saved RootfsPath = %q, want %q", savedCfg.RootfsPath, stagedPath)
	}
}
