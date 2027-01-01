package qemu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/pkg/model"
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

type fakeQMP struct {
	mu           sync.Mutex
	calls        []string
	migStatuses  []QMPMigrationInfo
	migIdx       int
	quitCalledAt int
}

func (f *fakeQMP) SystemPowerdown(context.Context) error {
	f.mu.Lock()
	f.calls = append(f.calls, "system_powerdown")
	f.mu.Unlock()
	return nil
}
func (f *fakeQMP) Quit(context.Context) error {
	f.mu.Lock()
	f.calls = append(f.calls, "quit")
	f.quitCalledAt = f.migIdx
	f.mu.Unlock()
	return nil
}
func (f *fakeQMP) Stop(context.Context) error {
	f.mu.Lock()
	f.calls = append(f.calls, "stop")
	f.mu.Unlock()
	return nil
}
func (f *fakeQMP) Cont(context.Context) error {
	f.mu.Lock()
	f.calls = append(f.calls, "cont")
	f.mu.Unlock()
	return nil
}
func (f *fakeQMP) Migrate(context.Context, string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "migrate")
	f.mu.Unlock()
	return nil
}
func (f *fakeQMP) QueryMigrate(context.Context) (*QMPMigrationInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "query-migrate")
	if f.migIdx < len(f.migStatuses) {
		st := f.migStatuses[f.migIdx]
		f.migIdx++
		return &st, nil
	}
	return &QMPMigrationInfo{Status: "completed"}, nil
}
func (f *fakeQMP) QueryStatus(context.Context) (*QMPStatus, error) {
	return &QMPStatus{Running: true, Status: "running"}, nil
}
func (f *fakeQMP) Close() error { return nil }

func TestHibernatePollsQueryMigrateBeforeQuit(t *testing.T) {
	stateDir := t.TempDir()
	qmp := &fakeQMP{
		migStatuses: []QMPMigrationInfo{
			{Status: "active"},
			{Status: "active"},
			{Status: "completed"},
		},
	}
	drv := NewDriver(Config{
		StateDir: stateDir,
		QMPDialFn: func(context.Context, string) (QMPConn, error) {
			return qmp, nil
		},
		ProcessAlive: func(int) bool { return false },
	})

	if err := cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID: "sb-hib-poll",
		Runtime:   model.RuntimeQEMU,
		QMPPath:   filepath.Join(stateDir, "qmp.sock"),
		StateDir:  stateDir,
		State:     string(cri.StateRunning),
	}); err != nil {
		t.Fatal(err)
	}

	snapDir := filepath.Join(stateDir, "snap")
	if err := drv.Hibernate(context.Background(), "sb-hib-poll", snapDir); err != nil {
		t.Fatalf("Hibernate: %v", err)
	}
	if qmp.quitCalledAt != 3 {
		t.Fatalf("expected Quit only after 3 query-migrate polls reached completed, quitCalledAt=%d calls=%v", qmp.quitCalledAt, qmp.calls)
	}

	// Failed migration must roll back via Cont and NOT call Quit.
	qmpFail := &fakeQMP{
		migStatuses: []QMPMigrationInfo{
			{Status: "active"},
			{Status: "failed", ErrorDesc: "out of space"},
		},
	}
	drvFail := NewDriver(Config{
		StateDir: stateDir,
		QMPDialFn: func(context.Context, string) (QMPConn, error) {
			return qmpFail, nil
		},
	})
	if err := drvFail.Hibernate(context.Background(), "sb-hib-poll", filepath.Join(stateDir, "snap-fail")); err == nil {
		t.Fatalf("expected error on failed migration")
	}
	joined := strings.Join(qmpFail.calls, ",")
	if !strings.Contains(joined, "cont") || strings.Contains(joined, "quit") {
		t.Fatalf("expected rollback cont without quit, calls=%v", qmpFail.calls)
	}
}

func TestDetectDiskFormatByMagicBytesAndNicNone(t *testing.T) {
	dir := t.TempDir()

	// Ubuntu cloud image (.img) with QCOW2 magic header must be detected as qcow2.
	cloudImg := filepath.Join(dir, "ubuntu-24.04-cloudimg.img")
	if err := os.WriteFile(cloudImg, []byte{'Q', 'F', 'I', 0xfb, 0x00, 0x00, 0x00, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectDiskFormat(cloudImg); got != "qcow2" {
		t.Errorf("DetectDiskFormat(.img with QFI\\xfb) = %q, want qcow2", got)
	}

	// Extensionless ArtifactCache raw ext4 blob must be detected as raw.
	rawBlob := filepath.Join(dir, "0123456789abcdef")
	if err := os.WriteFile(rawBlob, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectDiskFormat(rawBlob); got != "raw" {
		t.Errorf("DetectDiskFormat(extensionless raw) = %q, want raw", got)
	}

	// BuildArgs with empty TapName must emit -nic none (no default SLIRP NIC).
	args := BuildArgs(cri.SandboxConfig{
		ID:         "sb-no-net",
		RootfsPath: cloudImg,
	}, LaunchArgsOptions{Arch: "amd64"})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-nic none") {
		t.Errorf("expected -nic none when TapName is empty: %s", joined)
	}
	if !strings.Contains(joined, "format=qcow2") {
		t.Errorf("expected magic-detected format=qcow2 for .img: %s", joined)
	}
}

func TestCloudInitYAMLEscapingAndNoDoubleStartupScript(t *testing.T) {
	ud := buildUserData(CloudInitConfig{
		InstanceID:    "sb-1",
		Hostname:      "evil\nruncmd:\n  - id",
		SSHPublicKey:  "ssh-ed25519 AAA1 user1\nssh-ed25519 AAA2 user2\n",
		StartupScript: "echo \"hello\"\nprintf '\\x00'",
	}, "evil\nruncmd:\n  - id")

	// Hostname must be a single JSON-quoted scalar, not injecting top-level YAML keys.
	if strings.Contains(ud, "\nruncmd:\n  - id\n") {
		t.Fatalf("hostname injected raw YAML runcmd:\n%s", ud)
	}
	// Multi-line SSH keys must be split into separate YAML list items.
	if !strings.Contains(ud, `  - "ssh-ed25519 AAA1 user1"`) || !strings.Contains(ud, `  - "ssh-ed25519 AAA2 user2"`) {
		t.Fatalf("expected split quoted SSH keys in user-data:\n%s", ud)
	}

	// Whitespace-only DNS must not emit empty nameservers block.
	nc := buildNetworkConfig(CloudInitConfig{
		StaticIP:   "10.0.0.5/24",
		DNSServers: []string{"  ", ""},
	})
	if strings.Contains(nc, "nameservers:") {
		t.Fatalf("expected no nameservers block for whitespace DNS:\n%s", nc)
	}

	// Driver.Create must NOT embed StartupScript in cidata.iso (nodeagent owns StartupScript).
	stateDir := t.TempDir()
	sbDir, _ := cri.SandboxDir(stateDir, "sb-no-dup-script")
	_ = os.MkdirAll(sbDir, 0o750)
	diskPath := filepath.Join(sbDir, "disk.qcow2")
	_ = os.WriteFile(diskPath, []byte{'Q', 'F', 'I', 0xfb, 0, 0, 0, 3}, 0o640)

	drv := NewDriver(Config{StateDir: stateDir, DisableDefaultImagesFallback: true})
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:            "sb-no-dup-script",
		RootfsPath:    diskPath,
		StartupScript: "UNIQUE_STARTUP_SENTINEL_12345",
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	isoData, err := os.ReadFile(filepath.Join(sbDir, "cidata.iso"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(isoData, []byte("UNIQUE_STARTUP_SENTINEL_12345")) {
		t.Fatalf("cidata.iso should not contain StartupScript (double execution with nodeagent)")
	}

	// Duplicate Create must return ErrAlreadyExists.
	if _, err := drv.Create(context.Background(), cri.SandboxConfig{
		ID:         "sb-no-dup-script",
		RootfsPath: diskPath,
	}); !errors.Is(err, cri.ErrAlreadyExists) {
		t.Fatalf("duplicate Create err = %v, want ErrAlreadyExists", err)
	}
}

type qemuEOFStream struct {
	stdin  *bytes.Reader
	mu     sync.Mutex
	stdout bytes.Buffer
}

func (s *qemuEOFStream) Read(p []byte) (int, error) { return s.stdin.Read(p) }
func (s *qemuEOFStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdout.Write(p)
}
func (s *qemuEOFStream) Close() error { return nil }
func (s *qemuEOFStream) Output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdout.String()
}

type qemuPipeDialer struct{ srv *agent.Server }

func (p qemuPipeDialer) Dial(context.Context) (net.Conn, error) {
	c, s := net.Pipe()
	go p.srv.HandleConn(s)
	return c, nil
}

func TestQEMUExecStreamDrainsStdoutAfterStdinEOF(t *testing.T) {
	stateDir := t.TempDir()
	srv := agent.NewServer()
	drv := NewDriver(Config{
		StateDir:         stateDir,
		DisableAgentWait: true,
		AgentClientFactory: func(uint32, uint32) AgentClient {
			return agent.NewClientWithDialer(qemuPipeDialer{srv: srv})
		},
	})
	if err := cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID: "sb-q-eof",
		Runtime:   model.RuntimeQEMU,
		VsockCID:  77,
		StateDir:  stateDir,
		State:     string(cri.StateRunning),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream := &qemuEOFStream{stdin: bytes.NewReader([]byte("in"))}
	if err := drv.ExecStream(ctx, "sb-q-eof", cri.ExecSpec{
		Cmd: []string{"sh", "-c", "cat >/dev/null; sleep 0.1; printf 'qemu-drained-ok'"},
	}, stream); err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	if got := stream.Output(); got != "qemu-drained-ok" {
		t.Fatalf("stdout = %q, want qemu-drained-ok", got)
	}
}

func TestQEMUDoubleStartRejected(t *testing.T) {
	stateDir := t.TempDir()
	drv := NewDriver(Config{
		StateDir:     stateDir,
		ProcessAlive: func(pid int) bool { return pid == 99999 },
	})
	_ = cri.SaveSandboxConfig(stateDir, cri.SandboxConfig{ID: "sb-q-dup", StateDir: stateDir})
	_ = cri.SaveHandle(stateDir, &cri.Handle{
		SandboxID: "sb-q-dup",
		Runtime:   model.RuntimeQEMU,
		PID:       99999,
		StateDir:  stateDir,
		State:     string(cri.StateRunning),
	})
	if err := drv.Start(context.Background(), "sb-q-dup"); !errors.Is(err, cri.ErrAlreadyExists) {
		t.Fatalf("double Start err = %v, want ErrAlreadyExists", err)
	}
}

func TestQMPClientQueryMigrateCancelAndTaint(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "qmp-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sockPath := filepath.Join(dir, "qmp.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var stallNext atomic.Bool
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(`{"QMP":{"version":{"qemu":{"major":8}}}}` + "\r\n"))
		r := bufio.NewReader(conn)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if strings.Contains(line, "qmp_capabilities") {
				_, _ = conn.Write([]byte(`{"return":{}}` + "\r\n"))
			} else if strings.Contains(line, "query-migrate") {
				// Emit an interleaved async event before returning result.
				_, _ = conn.Write([]byte(`{"event":"MIGRATION","data":{"status":"completed"}}` + "\r\n"))
				_, _ = conn.Write([]byte(`{"return":{"status":"completed"}}` + "\r\n"))
			} else if stallNext.Load() {
				time.Sleep(2 * time.Second)
				return
			}
		}
	}()

	qc, err := DialQMP(context.Background(), sockPath)
	if err != nil {
		t.Fatalf("DialQMP: %v", err)
	}
	defer qc.Close()

	info, err := qc.QueryMigrate(context.Background())
	if err != nil || info.Status != "completed" {
		t.Fatalf("QueryMigrate = (%+v, %v), want completed", info, err)
	}

	// Cancel without deadline must abort promptly and taint the connection.
	stallNext.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := qc.Stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("QMP Execute did not respect cancel promptly: %v", time.Since(start))
	}
	// Subsequent call on tainted connection must fail immediately.
	if err := qc.Cont(context.Background()); err == nil {
		t.Fatalf("expected tainted QMP connection to reject subsequent Execute")
	}
}
