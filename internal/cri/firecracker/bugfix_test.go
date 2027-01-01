package firecracker

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

type eofThenCaptureStream struct {
	stdin  *bytes.Reader
	mu     sync.Mutex
	stdout bytes.Buffer
}

func (s *eofThenCaptureStream) Read(p []byte) (int, error) {
	return s.stdin.Read(p)
}
func (s *eofThenCaptureStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdout.Write(p)
}
func (s *eofThenCaptureStream) Close() error { return nil }
func (s *eofThenCaptureStream) Output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdout.String()
}

type pipeAgentDialer struct {
	srv *agent.Server
}

func (p pipeAgentDialer) Dial(_ context.Context) (net.Conn, error) {
	c, s := net.Pipe()
	go p.srv.HandleConn(s)
	return c, nil
}

func TestBridgeBinarySessionDrainsStdoutAfterStdinEOF(t *testing.T) {
	// P0 #1: Half-closing stdin (io.EOF) must NOT abort the session before the
	// guest flushes stdout and sends BinFrameExit.
	srv := agent.NewServer()
	agClient := agent.NewClientWithDialer(pipeAgentDialer{srv: srv})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Command sleeps briefly after reading stdin EOF before writing stdout.
	sess, err := agClient.StartBinaryStreamSession(ctx, agent.Request{
		Cmd: []string{"sh", "-c", "cat >/dev/null; sleep 0.1; printf 'drained-after-eof'"},
	})
	if err != nil {
		t.Fatalf("StartBinaryStreamSession: %v", err)
	}
	defer sess.Close()

	stream := &eofThenCaptureStream{stdin: bytes.NewReader([]byte("input"))}
	if err := bridgeBinarySession(ctx, sess, stream); err != nil {
		t.Fatalf("bridgeBinarySession: %v", err)
	}
	if got := stream.Output(); got != "drained-after-eof" {
		t.Fatalf("stdout = %q, want %q", got, "drained-after-eof")
	}
}

type hibernateFailAPI struct {
	fakeAPIClient
	resumeCalled atomic.Bool
	resumeCtxErr error
}

func (h *hibernateFailAPI) CreateSnapshot(context.Context, string, string) error {
	return errors.New("disk full")
}
func (h *hibernateFailAPI) Resume(ctx context.Context) error {
	h.resumeCalled.Store(true)
	h.resumeCtxErr = ctx.Err()
	return ctx.Err()
}

func TestDuplicateCreateStartAndHibernateRollback(t *testing.T) {
	stateDir := t.TempDir()
	kernel := filepath.Join(stateDir, "vmlinux")
	rootfs := filepath.Join(stateDir, "base.ext4")
	_ = os.WriteFile(kernel, []byte("\x7fELFkernel"), 0o644)
	_ = os.WriteFile(rootfs, []byte("base-rootfs"), 0o644)

	api := &hibernateFailAPI{}
	var alive atomic.Bool
	drv := NewDriver(Config{
		StateDir:         stateDir,
		DisableAgentWait: true,
		APIClientFactory: func(string) APIClient { return api },
		LaunchProcess: func(string, string, string, string) (*exec.Cmd, error) {
			alive.Store(true)
			return &exec.Cmd{}, nil
		},
		WaitForSocket: func(string, time.Duration) error { return nil },
		ProcessAlive:  func(int) bool { return alive.Load() },
	})

	ctx := context.Background()
	// Mismatched cfg.StateDir must be rejected.
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID:         "sb-bad-dir",
		StateDir:   t.TempDir(),
		KernelPath: kernel,
		RootfsPath: rootfs,
	}); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for mismatched StateDir, got %v", err)
	}

	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID:         "sb-dup-fc",
		KernelPath: kernel,
		RootfsPath: rootfs,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Duplicate Create must return ErrAlreadyExists.
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID:         "sb-dup-fc",
		KernelPath: kernel,
		RootfsPath: rootfs,
	}); !errors.Is(err, cri.ErrAlreadyExists) {
		t.Fatalf("duplicate Create err = %v, want ErrAlreadyExists", err)
	}

	// Start uses relative rootfs/vsock paths inside sbDir.
	if err := drv.Start(ctx, "sb-dup-fc"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(api.drives) == 0 || api.drives[0].PathOnHost != "rootfs.ext4" {
		t.Fatalf("expected relative rootfs path 'rootfs.ext4', got %+v", api.drives)
	}
	if api.vsock.UdsPath != "vsock.sock" {
		t.Fatalf("expected relative vsock path 'vsock.sock', got %q", api.vsock.UdsPath)
	}

	// Mark handle with live PID and verify double-Start is rejected.
	h, _ := cri.LoadHandle(stateDir, "sb-dup-fc")
	h.PID = 424242
	_ = cri.SaveHandle(stateDir, h)
	if err := drv.Start(ctx, "sb-dup-fc"); !errors.Is(err, cri.ErrAlreadyExists) {
		t.Fatalf("double Start err = %v, want ErrAlreadyExists", err)
	}

	// Hibernate failure with cancelled ctx must still resume using a fresh context.
	snapDir := filepath.Join(stateDir, "snap-fail")
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := drv.Hibernate(cancelledCtx, "sb-dup-fc", snapDir); err == nil {
		t.Fatalf("expected Hibernate error on CreateSnapshot failure")
	}
	if !api.resumeCalled.Load() {
		t.Fatalf("expected rollback Resume to be called")
	}
	if api.resumeCtxErr != nil {
		t.Fatalf("rollback Resume received expired ctx: %v", api.resumeCtxErr)
	}
	if _, err := os.Stat(filepath.Join(snapDir, "vm.snap")); !os.IsNotExist(err) {
		t.Fatalf("expected partial vm.snap cleaned up")
	}
}

type clockSyncAgent struct {
	fakeAgentClient
	clockSynced atomic.Bool
}

func (c *clockSyncAgent) ClockSync(context.Context, int64) error {
	c.clockSynced.Store(true)
	return nil
}

func TestRestoreCallsClockSync(t *testing.T) {
	stateDir := t.TempDir()
	snapDir := filepath.Join(stateDir, "snap")
	_ = os.MkdirAll(snapDir, 0o755)
	ag := &clockSyncAgent{}
	drv := NewDriver(Config{
		StateDir:           stateDir,
		AgentReadyTimeout:  time.Second,
		APIClientFactory:   func(string) APIClient { return &fakeAPIClient{} },
		AgentClientFactory: func(string, int) AgentClient { return ag },
		LaunchProcess:      func(string, string, string, string) (*exec.Cmd, error) { return &exec.Cmd{}, nil },
		WaitForSocket:      func(string, time.Duration) error { return nil },
	})
	if _, err := drv.Restore(context.Background(), cri.SandboxConfig{ID: "sb-restore-cs"}, snapDir); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !ag.clockSynced.Load() {
		t.Fatalf("expected Restore to invoke ClockSync after agent readiness")
	}
}
