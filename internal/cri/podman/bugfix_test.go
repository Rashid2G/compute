package podman

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
)

type mockPTYStream struct {
	mu       sync.Mutex
	resizedR uint16
	resizedC uint16
	closed   chan struct{}
}

func (m *mockPTYStream) Read(p []byte) (int, error) {
	<-m.closed
	return 0, io.EOF
}
func (m *mockPTYStream) Write(p []byte) (int, error) { return len(p), nil }
func (m *mockPTYStream) Resize(rows, cols uint16) error {
	m.mu.Lock()
	m.resizedR = rows
	m.resizedC = cols
	m.mu.Unlock()
	return nil
}
func (m *mockPTYStream) Close() error {
	select {
	case <-m.closed:
	default:
		close(m.closed)
	}
	return nil
}

type resizableTestStream struct {
	mu      sync.Mutex
	handler func(rows, cols uint16)
	closed  chan struct{}
}

func (s *resizableTestStream) SetResizeHandler(fn func(rows, cols uint16)) {
	s.mu.Lock()
	s.handler = fn
	s.mu.Unlock()
}
func (s *resizableTestStream) TriggerResize(rows, cols uint16) {
	s.mu.Lock()
	fn := s.handler
	s.mu.Unlock()
	if fn != nil {
		fn(rows, cols)
	}
}
func (s *resizableTestStream) Read(p []byte) (int, error) {
	<-s.closed
	return 0, io.EOF
}
func (s *resizableTestStream) Write(p []byte) (int, error) { return len(p), nil }
func (s *resizableTestStream) Close() error {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

func TestExecStreamResizeForwardedToPTY(t *testing.T) {
	stateDir := t.TempDir()
	ptyMock := &mockPTYStream{closed: make(chan struct{})}

	drv := NewDriver(Config{
		StateDir: stateDir,
		Runner: &recordingRunner{
			stdout: []byte("cid_resize_1\n"),
		},
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
		StartInteractive: func(ctx context.Context, bin string, args []string, rows, cols uint16) (PTYStream, error) {
			return ptyMock, nil
		},
	})

	ctx := context.Background()
	if _, err := drv.Create(ctx, cri.SandboxConfig{ID: "sbx_pty_resize"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	stream := &resizableTestStream{closed: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		done <- drv.ExecStream(ctx, "sbx_pty_resize", cri.ExecSpec{
			Cmd:  []string{"/bin/sh"},
			TTY:  true,
			Rows: 24,
			Cols: 80,
		}, stream)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stream.TriggerResize(40, 120)
		ptyMock.mu.Lock()
		r, c := ptyMock.resizedR, ptyMock.resizedC
		ptyMock.mu.Unlock()
		if r == 40 && c == 120 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = stream.Close()
	_ = ptyMock.Close()
	<-done

	ptyMock.mu.Lock()
	defer ptyMock.mu.Unlock()
	if ptyMock.resizedR != 40 || ptyMock.resizedC != 120 {
		t.Fatalf("PTY resize = (%d, %d), want (40, 120)", ptyMock.resizedR, ptyMock.resizedC)
	}
}

type recordingRunner struct {
	mu     sync.Mutex
	calls  [][]string
	stdout []byte
}

func (r *recordingRunner) Run(_ context.Context, bin string, args []string, _ io.Reader) (CommandResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string{bin}, args...))
	r.mu.Unlock()
	return CommandResult{Stdout: r.stdout}, nil
}

type mockLoopMounter struct {
	mu        sync.Mutex
	mounted   map[string]string // targetDir -> imagePath
	unmounted []string
}

func (m *mockLoopMounter) MountLoop(_ context.Context, imagePath, targetDir string, _ bool) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	m.mu.Lock()
	if m.mounted == nil {
		m.mounted = make(map[string]string)
	}
	m.mounted[targetDir] = imagePath
	m.mu.Unlock()
	return nil
}

func (m *mockLoopMounter) Unmount(_ context.Context, targetDir string) error {
	m.mu.Lock()
	m.unmounted = append(m.unmounted, targetDir)
	m.mu.Unlock()
	return nil
}

func TestLoopMountExt4VolumeAndCleanup(t *testing.T) {
	stateDir := t.TempDir()
	ext4Img := filepath.Join(stateDir, "vol_data.ext4")
	if err := os.WriteFile(ext4Img, []byte("fake-ext4-image"), 0o600); err != nil {
		t.Fatalf("WriteFile ext4: %v", err)
	}

	runner := &recordingRunner{stdout: []byte("cid_vol_1\n")}
	mounter := &mockLoopMounter{}

	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             runner,
		Mounter:            mounter,
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
	})

	ctx := context.Background()
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID: "sbx_pod_vol",
		Volumes: []cri.VolumeMount{
			{
				ID:        "vol_1",
				HostPath:  ext4Img,
				MountPath: "/mnt/data",
			},
		},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	expectedMountDir := filepath.Join(stateDir, "sandboxes", "sbx_pod_vol", "mounts", "vol_1")
	mounter.mu.Lock()
	gotImg := mounter.mounted[expectedMountDir]
	mounter.mu.Unlock()
	if gotImg != ext4Img {
		t.Fatalf("expected loop mount %s -> %s, got %q", ext4Img, expectedMountDir, gotImg)
	}

	// Verify podman create received the mounted directory, NOT the raw .ext4 file.
	runner.mu.Lock()
	createArgs := strings.Join(runner.calls[0], " ")
	runner.mu.Unlock()
	if !strings.Contains(createArgs, "source="+expectedMountDir+",target=/mnt/data") {
		t.Fatalf("podman create args did not bind-mount loop dir: %s", createArgs)
	}

	// Verify Delete unmounts the loop mount before removing sandbox dir.
	if err := drv.Delete(ctx, "sbx_pod_vol"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mounter.mu.Lock()
	unmounted := append([]string(nil), mounter.unmounted...)
	mounter.mu.Unlock()
	found := false
	for _, u := range unmounted {
		if u == expectedMountDir {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %s to be unmounted on Delete, got %v", expectedMountDir, unmounted)
	}
}
