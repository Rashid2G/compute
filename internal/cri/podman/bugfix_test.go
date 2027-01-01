package podman

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/pkg/model"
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

func TestPodmanSecurityImageRefFlagInjectionAndMountCSV(t *testing.T) {
	// P0 #6: Reject CLI flag injection via cfg.ImageRef and leading-dash flags.
	for _, bad := range []string{"--privileged", "-v=/:/host", "-e", "alpine..evil", "img with space"} {
		if _, err := BuildCreateArgs(cri.SandboxConfig{
			ID:       "sb-inj",
			ImageRef: bad,
			Cmd:      []string{"docker.io/library/alpine:3.20"},
		}, CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
			t.Errorf("BuildCreateArgs(ImageRef=%q) = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// Verify --init and -- separator before imageRef.
	args, err := BuildCreateArgs(cri.SandboxConfig{
		ID:       "sb-safe",
		ImageRef: "docker.io/library/alpine:3.20",
		Cmd:      []string{"/bin/sh"},
	}, CreateArgsOptions{})
	if err != nil {
		t.Fatalf("BuildCreateArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--init") {
		t.Errorf("expected --init in %s", joined)
	}
	if !strings.Contains(joined, "-- docker.io/library/alpine:3.20 /bin/sh") {
		t.Errorf("expected -- before imageRef in %s", joined)
	}

	// P1 #23: Reject commas in mount paths (CSV option injection).
	if _, err := BuildCreateArgs(cri.SandboxConfig{
		ID:       "sb-csv",
		ImageRef: DefaultImageRef,
		Volumes: []cri.VolumeMount{
			{ID: "v1", HostPath: "/srv/a,readonly=false", MountPath: "/data"},
		},
	}, CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for comma in HostPath, got %v", err)
	}
	if _, err := BuildCreateArgs(cri.SandboxConfig{
		ID:       "sb-csv2",
		ImageRef: DefaultImageRef,
		Volumes: []cri.VolumeMount{
			{ID: "v1", HostPath: "/srv/a", MountPath: "/data,type=tmpfs"},
		},
	}, CreateArgsOptions{}); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Errorf("expected ErrInvalidConfig for comma in MountPath, got %v", err)
	}
}

type failingUnmountMounter struct {
	mockLoopMounter
	unmountErr error
}

func (f *failingUnmountMounter) Unmount(ctx context.Context, targetDir string) error {
	_ = f.mockLoopMounter.Unmount(ctx, targetDir)
	return f.unmountErr
}

func TestPodmanDeleteAbortsRemoveAllWhenUnmountFails(t *testing.T) {
	// P0 #7: Never wipe persistent ext4 volume data when Unmount fails (e.g. EBUSY).
	stateDir := t.TempDir()
	ext4Img := filepath.Join(stateDir, "persist.ext4")
	if err := os.WriteFile(ext4Img, []byte("ext4-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	mounter := &failingUnmountMounter{unmountErr: errors.New("device or resource busy")}
	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             &recordingRunner{stdout: []byte("cid_ebusy\n")},
		Mounter:            mounter,
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
	})

	ctx := context.Background()
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID: "sb-ebusy",
		Volumes: []cri.VolumeMount{
			{ID: "vol1", HostPath: ext4Img, MountPath: "/data"},
		},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Place a sentinel file inside the mounted volume directory.
	sentinel := filepath.Join(stateDir, "sandboxes", "sb-ebusy", "mounts", "vol1", "important.db")
	if err := os.WriteFile(sentinel, []byte("DO-NOT-DELETE"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := drv.Delete(ctx, "sb-ebusy")
	if err == nil {
		t.Fatalf("expected Delete to fail when Unmount returns EBUSY")
	}
	if _, statErr := os.Stat(sentinel); statErr != nil {
		t.Fatalf("sentinel file inside active mount was deleted! err=%v", statErr)
	}
}

func TestPodmanStopStartRemountsLoopVolumes(t *testing.T) {
	// P0 #9: Stop unmounts loop ext4 volumes; subsequent Start must remount
	// from preserved original .ext4 path in launch.json.
	stateDir := t.TempDir()
	ext4Img := filepath.Join(stateDir, "data.ext4")
	if err := os.WriteFile(ext4Img, []byte("ext4"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mountCount int
	mounter := &countingMounter{onMount: func() { mountCount++ }}
	runner := &mockRunner{
		fn: func(_ string, args []string, _ string) (CommandResult, error) {
			if len(args) > 0 && args[0] == "create" {
				return CommandResult{Stdout: []byte("cid_remount\n")}, nil
			}
			if len(args) > 0 && args[0] == "inspect" {
				return CommandResult{Stdout: []byte(`[{"State":{"Running":true,"Pid":999}}]`)}, nil
			}
			return CommandResult{}, nil
		},
	}

	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             runner,
		Mounter:            mounter,
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
	})

	ctx := context.Background()
	if _, err := drv.Create(ctx, cri.SandboxConfig{
		ID:      "sb-remount",
		Volumes: []cri.VolumeMount{{ID: "data", HostPath: ext4Img, MountPath: "/data"}},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if mountCount != 1 {
		t.Fatalf("mountCount after Create = %d, want 1", mountCount)
	}

	// First Start right after Create: already mounted, no redundant mount.
	if err := drv.Start(ctx, "sb-remount"); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if mountCount != 1 {
		t.Fatalf("mountCount after first Start = %d, want 1", mountCount)
	}

	// Stop unmounts loop volume.
	if err := drv.Stop(ctx, "sb-remount", time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Second Start MUST remount the original .ext4 image.
	if err := drv.Start(ctx, "sb-remount"); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if mountCount != 2 {
		t.Fatalf("mountCount after Stop->Start = %d, want 2 (remounted)", mountCount)
	}
	if mounter.lastImage != ext4Img {
		t.Fatalf("remounted image = %q, want %q", mounter.lastImage, ext4Img)
	}
}

type countingMounter struct {
	mu        sync.Mutex
	onMount   func()
	lastImage string
}

func (c *countingMounter) MountLoop(_ context.Context, imagePath, targetDir string, _ bool) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	c.mu.Lock()
	c.lastImage = imagePath
	if c.onMount != nil {
		c.onMount()
	}
	c.mu.Unlock()
	return nil
}

func (c *countingMounter) Unmount(_ context.Context, _ string) error { return nil }

func TestPodmanCreateLoadsOCITarRootfsPath(t *testing.T) {
	stateDir := t.TempDir()
	tarPath := filepath.Join(stateDir, "app-image.tar")
	if err := os.WriteFile(tarPath, []byte("fake-oci-tar"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &mockRunner{
		fn: func(_ string, args []string, _ string) (CommandResult, error) {
			if len(args) > 0 && args[0] == "load" {
				return CommandResult{Stdout: []byte("Loaded image: localhost/custom-app:v1\n")}, nil
			}
			if len(args) > 0 && args[0] == "create" {
				return CommandResult{Stdout: []byte("cid_oci_1\n")}, nil
			}
			return CommandResult{}, nil
		},
	}

	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             runner,
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
	})

	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:         "sb-oci-tar",
		RootfsPath: tarPath,
	}); err != nil {
		t.Fatalf("Create with RootfsPath: %v", err)
	}
	if len(runner.calls) < 2 {
		t.Fatalf("expected podman load + podman create calls, got %d", len(runner.calls))
	}
	if strings.Join(runner.calls[0].args, " ") != "load -q -i "+tarPath {
		t.Errorf("first call = %v, want load -q -i %s", runner.calls[0].args, tarPath)
	}
	if !strings.Contains(strings.Join(runner.calls[1].args, " "), "-- localhost/custom-app:v1") {
		t.Errorf("create call did not use loaded image ref: %v", runner.calls[1].args)
	}
}

type blockingReadStream struct {
	mu     sync.Mutex
	out    bytes.Buffer
	closed chan struct{}
}

func (s *blockingReadStream) Read(_ []byte) (int, error) {
	<-s.closed
	return 0, io.EOF
}
func (s *blockingReadStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.Write(p)
}
func (s *blockingReadStream) Close() error {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

func TestPodmanExecStreamNonTTYDoesNotDeadlockOnOpenStdin(t *testing.T) {
	// P0 #8: Non-TTY ExecStream must return promptly when the remote command
	// exits even if stream.Read() has NOT returned EOF yet.
	dir := t.TempDir()
	stub := filepath.Join(dir, "podman-stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf 'hello-non-tty'\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	drv := NewDriver(Config{
		BinaryPath: stub,
		StateDir:   dir,
	})
	_ = cri.SaveHandle(dir, &cri.Handle{
		SandboxID:   "sb-nontty",
		Runtime:     model.RuntimePodman,
		ContainerID: "ctr-nontty",
		StateDir:    dir,
		State:       string(cri.StateRunning),
	})

	stream := &blockingReadStream{closed: make(chan struct{})}
	defer stream.Close()

	done := make(chan error, 1)
	go func() {
		done <- drv.ExecStream(context.Background(), "sb-nontty", cri.ExecSpec{
			Cmd: []string{"echo", "hi"},
			TTY: false,
		}, stream)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ExecStream non-TTY returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("ExecStream non-TTY deadlocked waiting for stdin stream EOF")
	}

	stream.mu.Lock()
	got := stream.out.String()
	stream.mu.Unlock()
	if got != "hello-non-tty" {
		t.Fatalf("stdout = %q, want hello-non-tty", got)
	}
}

func TestExecCommandRunnerReturnsCtxErrOnTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := (execCommandRunner{}).Run(ctx, "/bin/sh", []string{"-c", "sleep 10"}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestPodmanVolumeIDTraversalAndStatusDisappearedContainer(t *testing.T) {
	stateDir := t.TempDir()
	ext4Img := filepath.Join(stateDir, "v.ext4")
	_ = os.WriteFile(ext4Img, []byte("x"), 0o600)

	runner := &mockRunner{
		fn: func(_ string, args []string, _ string) (CommandResult, error) {
			if len(args) > 0 && args[0] == "inspect" {
				return CommandResult{ExitCode: 125, Stderr: []byte("Error: no such container ctr-gone")}, nil
			}
			return CommandResult{}, nil
		},
	}
	drv := NewDriver(Config{
		StateDir:           stateDir,
		Runner:             runner,
		Mounter:            &mockLoopMounter{},
		ProbePQuotaFn:      func(string) bool { return false },
		SELinuxEnforcingFn: func() bool { return false },
	})

	// Traversal vol.ID must be rejected.
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:      "sb-bad-volid",
		Volumes: []cri.VolumeMount{{ID: "../../escape", HostPath: ext4Img, MountPath: "/data"}},
	}); !errors.Is(err, cri.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for traversal vol.ID, got %v", err)
	}

	// Disappeared container in Status must report StateStopped, PID 0.
	_ = cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID:   "sb-gone",
		Runtime:     model.RuntimePodman,
		ContainerID: "ctr-gone",
		PID:         1234,
		StateDir:    stateDir,
		State:       string(cri.StateRunning),
	})
	st, err := drv.Status(context.Background(), "sb-gone")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != cri.StateStopped || st.PID != 0 {
		t.Fatalf("Status for disappeared container = (%s, pid=%d), want (Stopped, 0)", st.State, st.PID)
	}
}

func TestInteractivePTYResizeAndConcurrentClose(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	p, err := startInteractivePTY(context.Background(), "/bin/sh", []string{"-c", "printf 'pty-ok'; sleep 0.2"}, 24, 80)
	if err != nil {
		if errors.Is(err, os.ErrPermission) || os.IsNotExist(err) {
			t.Skipf("pty unavailable: %v", err)
		}
		t.Fatalf("startInteractivePTY: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = p.Resize(30, 100)
		}
	}()

	buf := make([]byte, 256)
	_, _ = p.Read(buf)
	_ = p.Close()
	wg.Wait()
}
