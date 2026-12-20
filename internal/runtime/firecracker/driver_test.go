package firecracker

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	fcclient "github.com/Rashid2G/compute/internal/firecracker"
	fcnode "github.com/Rashid2G/compute/internal/node/runtime/firecracker"
	"github.com/Rashid2G/compute/internal/runtime"
)

type fakeProcess struct {
	pid      int
	apiSock  string
	vsockUDS string
	exitCh   chan struct{}

	mu          sync.Mutex
	stopped     bool
	cleaned     bool
	stopTimeout time.Duration
	exitOnce    sync.Once
}

func newFakeProcess(pid int, apiSock, vsockUDS string) *fakeProcess {
	return &fakeProcess{
		pid:      pid,
		apiSock:  apiSock,
		vsockUDS: vsockUDS,
		exitCh:   make(chan struct{}),
	}
}

func (p *fakeProcess) PID() int                { return p.pid }
func (p *fakeProcess) APISock() string         { return p.apiSock }
func (p *fakeProcess) VsockUDS() string        { return p.vsockUDS }
func (p *fakeProcess) Exited() <-chan struct{} { return p.exitCh }
func (p *fakeProcess) Wait() error {
	<-p.exitCh
	return nil
}
func (p *fakeProcess) Stop(timeout time.Duration) error {
	p.mu.Lock()
	p.stopped = true
	p.stopTimeout = timeout
	p.mu.Unlock()
	p.exitOnce.Do(func() { close(p.exitCh) })
	return nil
}
func (p *fakeProcess) Cleanup() error {
	p.mu.Lock()
	p.cleaned = true
	p.mu.Unlock()
	return nil
}

type fakeLauncher struct {
	mu          sync.Mutex
	directCalls []LaunchOptions
	jailerCalls []fcnode.JailerOptions
	nextProc    *fakeProcess
	err         error
}

func (l *fakeLauncher) LaunchDirect(_ context.Context, opts LaunchOptions) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.directCalls = append(l.directCalls, opts)
	if l.err != nil {
		return nil, l.err
	}
	if l.nextProc != nil {
		return l.nextProc, nil
	}
	return newFakeProcess(1234, opts.SocketPath, ""), nil
}

func (l *fakeLauncher) LaunchJailer(_ context.Context, opts fcnode.JailerOptions) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.jailerCalls = append(l.jailerCalls, opts)
	if l.err != nil {
		return nil, l.err
	}
	if l.nextProc != nil {
		return l.nextProc, nil
	}
	apiSock := filepath.Join(opts.ChrootBaseDir, "firecracker", opts.ID, "root", "run", "fc.sock")
	vsock := filepath.Join(opts.ChrootBaseDir, "firecracker", opts.ID, "root", "vsock.sock")
	return newFakeProcess(5678, apiSock, vsock), nil
}

type fakeAPIClient struct {
	mu             sync.Mutex
	machineCfg     *fcclient.MachineConfig
	bootSource     *fcclient.BootSource
	drives         []fcclient.Drive
	ifaces         []fcclient.NetworkInterface
	vsock          *fcclient.VsockConfig
	started        bool
	paused         bool
	resumed        bool
	ctrlAltDel     bool
	snapshotCalls  []string
	loadSnapParams *fcclient.SnapshotLoadParams

	startErr        error
	snapshotErr     error
	loadSnapshotErr error
	writeSnapFiles  bool
}

func (c *fakeAPIClient) SetMachineConfig(_ context.Context, cfg fcclient.MachineConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := cfg
	c.machineCfg = &cp
	return nil
}
func (c *fakeAPIClient) SetBootSource(_ context.Context, bs fcclient.BootSource) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := bs
	c.bootSource = &cp
	return nil
}
func (c *fakeAPIClient) AttachDrive(_ context.Context, d fcclient.Drive) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drives = append(c.drives, d)
	return nil
}
func (c *fakeAPIClient) AttachNetworkInterface(_ context.Context, i fcclient.NetworkInterface) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ifaces = append(c.ifaces, i)
	return nil
}
func (c *fakeAPIClient) SetVsock(_ context.Context, v fcclient.VsockConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := v
	c.vsock = &cp
	return nil
}
func (c *fakeAPIClient) StartInstance(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.startErr != nil {
		return c.startErr
	}
	c.started = true
	return nil
}
func (c *fakeAPIClient) Pause(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused = true
	return nil
}
func (c *fakeAPIClient) Resume(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumed = true
	return nil
}
func (c *fakeAPIClient) CreateSnapshot(_ context.Context, snapPath, memPath string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshotCalls = append(c.snapshotCalls, snapPath, memPath)
	if c.snapshotErr != nil {
		return c.snapshotErr
	}
	if c.writeSnapFiles {
		if err := os.WriteFile(snapPath, []byte("snap-state"), 0644); err != nil {
			return err
		}
		if err := os.WriteFile(memPath, []byte("mem-bytes-12345"), 0644); err != nil {
			return err
		}
	}
	return nil
}
func (c *fakeAPIClient) LoadSnapshotWithOptions(_ context.Context, params fcclient.SnapshotLoadParams) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := params
	c.loadSnapParams = &cp
	return c.loadSnapshotErr
}
func (c *fakeAPIClient) SendCtrlAltDel(context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ctrlAltDel = true
	return nil
}

type fakeAgentClient struct {
	mu           sync.Mutex
	lastExecReq  *agent.Request
	execResp     *agent.Response
	execErr      error
	shutdownCall bool
	streamFn     func(ctx context.Context, req agent.Request) (*agent.StreamSession, error)
}

func (a *fakeAgentClient) Ping(context.Context) error                     { return nil }
func (a *fakeAgentClient) WaitReady(context.Context, time.Duration) error { return nil }
func (a *fakeAgentClient) Exec(_ context.Context, req agent.Request) (*agent.Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cp := req
	a.lastExecReq = &cp
	return a.execResp, a.execErr
}
func (a *fakeAgentClient) StartStreamSession(ctx context.Context, req agent.Request) (*agent.StreamSession, error) {
	if a.streamFn != nil {
		return a.streamFn(ctx, req)
	}
	return nil, errors.New("stream unsupported in fake")
}
func (a *fakeAgentClient) Shutdown(context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.shutdownCall = true
	return nil
}

func TestProbeReportsFirecrackerCapabilities(t *testing.T) {
	d := NewDriver(Config{
		ProbeFunc: func(context.Context) runtime.Capabilities {
			return runtime.Capabilities{
				Available: true,
				Version:   "Firecracker v1.9.0",
				Features:  map[string]bool{"jailer": true},
			}
		},
	})
	if d.Kind() != runtime.KindFirecracker {
		t.Fatalf("Kind() = %q; want firecracker", d.Kind())
	}
	caps := d.Probe(context.Background())
	if caps.Kind != runtime.KindFirecracker || !caps.Available || !caps.RequiresKVM ||
		!caps.SupportsSuspend || !caps.SupportsDiskExport || !caps.SupportsConsole || !caps.SupportsBridgeNet {
		t.Fatalf("unexpected caps: %+v", caps)
	}
	if !caps.Features["jailer"] || !caps.Features["vsock"] {
		t.Fatalf("expected jailer and vsock features, got %+v", caps.Features)
	}
}

func TestPrepareStartStopDeleteLifecycle(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	launcher := &fakeLauncher{}
	api := &fakeAPIClient{}
	ag := &fakeAgentClient{}
	proc := newFakeProcess(4321, filepath.Join(tmpDir, "sb-1", "fc.sock"), "")
	launcher.nextProc = proc

	d := NewDriver(Config{
		WorkDir:            tmpDir,
		Launcher:           launcher,
		APIClientFactory:   func(string) APIClient { return api },
		AgentClientFactory: func(string, int) AgentClient { return ag },
		WaitForSocket:      func(string, time.Duration) error { return nil },
		ProcessAlive:       func(int) bool { return false },
		SignalProcess:      func(int, syscall.Signal) error { return nil },
	})

	// Validation errors
	if _, err := d.Prepare(ctx, runtime.SandboxSpec{ID: "../escape", VCPUs: 1, MemoryMB: 256, KernelPath: "k", RootfsPath: "r"}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for path traversal, got %v", err)
	}
	if _, err := d.Prepare(ctx, runtime.SandboxSpec{ID: "sb-1", VCPUs: 0, MemoryMB: 256, KernelPath: "k", RootfsPath: "r"}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for zero vcpus, got %v", err)
	}

	spec := runtime.SandboxSpec{
		ID:         "sb-1",
		Kind:       runtime.KindFirecracker,
		VCPUs:      2,
		MemoryMB:   1024,
		KernelPath: "/images/vmlinux",
		RootfsPath: "/images/rootfs.ext4",
		ExtraDrives: []runtime.DriveSpec{
			{ID: "data0", HostPath: "/volumes/data0.ext4", ReadOnly: false},
		},
		Net: &runtime.NetAttachment{TAPName: "tap0", MAC: "AA:BB:CC:00:00:01"},
	}

	prep, err := d.Prepare(ctx, spec)
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if prep.VsockCID < 3 {
		t.Fatalf("expected VsockCID >= 3, got %d", prep.VsockCID)
	}
	rawCfg, err := os.ReadFile(prep.ConfigPath)
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	var parsed fcnode.VMConfig
	if err := json.Unmarshal(rawCfg, &parsed); err != nil {
		t.Fatalf("unmarshal config.json: %v", err)
	}
	if parsed.MachineConfig.VcpuCount != 2 || parsed.MachineConfig.MemSizeMib != 1024 || len(parsed.Drives) != 2 {
		t.Fatalf("unexpected vm config: %+v", parsed)
	}

	// Start direct
	handle, err := d.Start(ctx, prep, spec.Net)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if handle.PID != 4321 || handle.RuntimeID != "sb-1" || handle.SocketPath != prep.SocketPath || handle.VsockPath != prep.VsockPath {
		t.Fatalf("unexpected handle: %+v", handle)
	}
	if !api.started || api.machineCfg == nil || api.machineCfg.VCPUCount != 2 || len(api.drives) != 2 || len(api.ifaces) != 1 || api.vsock == nil {
		t.Fatalf("api calls incomplete: started=%v cfg=%+v drives=%+v ifaces=%+v vsock=%+v",
			api.started, api.machineCfg, api.drives, api.ifaces, api.vsock)
	}

	inst := &runtime.SandboxInstance{
		ID:         "sb-1",
		Kind:       runtime.KindFirecracker,
		Dir:        prep.Dir,
		RootfsPath: prep.RootfsPath,
		Handle:     handle,
		Net:        spec.Net,
	}

	st, err := d.Status(ctx, inst)
	if err != nil || !st.Running || st.PID != 4321 {
		t.Fatalf("Status = %+v, %v; want running pid 4321", st, err)
	}

	// Reconcile while running
	events, err := d.Reconcile(ctx, []runtime.SandboxInstance{*inst})
	if err != nil || len(events) != 1 || events[0].Action != "none" || !events[0].State.Running {
		t.Fatalf("Reconcile running = %+v, %v", events, err)
	}

	// Stop
	if err := d.Stop(ctx, inst, 3*time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if !ag.shutdownCall || !api.ctrlAltDel || !proc.stopped {
		t.Fatalf("expected graceful shutdown + ctrlaltdel + stop: ag=%v cad=%v stopped=%v",
			ag.shutdownCall, api.ctrlAltDel, proc.stopped)
	}

	st, err = d.Status(ctx, inst)
	if err != nil || !st.Stopped {
		t.Fatalf("Status after stop = %+v, %v; want stopped", st, err)
	}

	// Reconcile after stopped
	events, err = d.Reconcile(ctx, []runtime.SandboxInstance{*inst})
	if err != nil || len(events) != 1 || events[0].Action != "mark_stopped" {
		t.Fatalf("Reconcile stopped = %+v, %v", events, err)
	}

	// Delete removes dir
	if err := d.Delete(ctx, inst); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := os.Stat(prep.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected sandbox dir removed, stat err=%v", err)
	}
}

func TestStartRollsBackOnAPIErrorAndSupportsJailer(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	// Rollback on StartInstance failure
	failProc := newFakeProcess(9001, "", "")
	launcher := &fakeLauncher{nextProc: failProc}
	api := &fakeAPIClient{startErr: errors.New("boom")}
	d := NewDriver(Config{
		WorkDir:          tmpDir,
		Launcher:         launcher,
		APIClientFactory: func(string) APIClient { return api },
		WaitForSocket:    func(string, time.Duration) error { return nil },
	})
	prep, err := d.Prepare(ctx, runtime.SandboxSpec{
		ID: "sb-fail", VCPUs: 1, MemoryMB: 256, KernelPath: "k", RootfsPath: "r",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := d.Start(ctx, prep, nil); err == nil {
		t.Fatalf("expected Start error")
	}
	if !failProc.stopped || !failProc.cleaned {
		t.Fatalf("expected rollback stop+cleanup on start failure: stopped=%v cleaned=%v", failProc.stopped, failProc.cleaned)
	}

	// Jailer launch
	jLauncher := &fakeLauncher{}
	jd := NewDriver(Config{
		WorkDir:       tmpDir,
		ChrootBaseDir: filepath.Join(tmpDir, "jailer"),
		UseJailer:     true,
		Launcher:      jLauncher,
		WaitForSocket: func(string, time.Duration) error { return nil },
	})
	jPrep, err := jd.Prepare(ctx, runtime.SandboxSpec{
		ID: "sb-jail", VCPUs: 2, MemoryMB: 512, KernelPath: "k", RootfsPath: "r",
		Net: &runtime.NetAttachment{TAPName: "tap1", MAC: "AA:BB:CC:00:00:02", NetNSPath: "/var/run/netns/sb1"},
	})
	if err != nil {
		t.Fatalf("Prepare jailer: %v", err)
	}
	h, err := jd.Start(ctx, jPrep, &runtime.NetAttachment{TAPName: "tap1", MAC: "AA:BB:CC:00:00:02", NetNSPath: "/var/run/netns/sb1"})
	if err != nil {
		t.Fatalf("Start jailer: %v", err)
	}
	if len(jLauncher.jailerCalls) != 1 || h.PID != 5678 {
		t.Fatalf("expected 1 jailer call with pid 5678, got calls=%d handle=%+v", len(jLauncher.jailerCalls), h)
	}
}

func TestStopExternalPID(t *testing.T) {
	calls := 0
	var sigs []syscall.Signal
	d := NewDriver(Config{
		ProcessAlive: func(int) bool {
			calls++
			return calls == 1 // alive initially, dead after SIGTERM
		},
		SignalProcess: func(_ int, sig syscall.Signal) error {
			sigs = append(sigs, sig)
			return nil
		},
	})
	inst := &runtime.SandboxInstance{
		ID:     "ext-1",
		Kind:   runtime.KindFirecracker,
		Handle: runtime.RuntimeHandle{PID: 7777},
	}
	if err := d.Stop(context.Background(), inst, 200*time.Millisecond); err != nil {
		t.Fatalf("Stop external PID failed: %v", err)
	}
	if len(sigs) != 1 || sigs[0] != syscall.SIGTERM {
		t.Fatalf("expected single SIGTERM, got %v", sigs)
	}
}

func TestExecAndOpenConsole(t *testing.T) {
	ctx := context.Background()
	ag := &fakeAgentClient{
		execResp: &agent.Response{
			Status:     agent.StatusOK,
			Stdout:     "hello world\n",
			Stderr:     "warn\n",
			ExitCode:   0,
			DurationMS: 42,
		},
	}
	d := NewDriver(Config{
		AgentClientFactory: func(string, int) AgentClient { return ag },
	})
	inst := &runtime.SandboxInstance{
		ID:     "sb-exec",
		Kind:   runtime.KindFirecracker,
		Handle: runtime.RuntimeHandle{VsockPath: "/tmp/vsock.sock"},
	}

	res, err := d.Exec(ctx, inst, runtime.ExecRequest{
		Command: []string{"echo", "hello"},
		Env:     map[string]string{"FOO": "bar"},
		WorkDir: "/work",
		Stdin:   []byte("input"),
		Timeout: 1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if string(res.Stdout) != "hello world\n" || string(res.Stderr) != "warn\n" || res.ExitCode != 0 || res.Duration != 42*time.Millisecond {
		t.Fatalf("unexpected exec result: %+v", res)
	}
	if ag.lastExecReq == nil || ag.lastExecReq.TimeoutSec != 2 || ag.lastExecReq.WorkDir != "/work" || ag.lastExecReq.Stdin != "input" {
		t.Fatalf("unexpected agent request: %+v", ag.lastExecReq)
	}

	// Empty command rejected
	if _, err := d.Exec(ctx, inst, runtime.ExecRequest{}); !errors.Is(err, runtime.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec, got %v", err)
	}

	// OpenConsole via real unix socket stream session
	sockPath := filepath.Join(t.TempDir(), "vsock.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		_, _ = r.ReadString('\n') // CONNECT
		_, _ = conn.Write([]byte("OK 12345\n"))
		_, _ = r.ReadString('\n') // exec_stream request
		line, _ := r.ReadString('\n')
		var inFrame agent.StreamFrame
		_ = json.Unmarshal([]byte(line), &inFrame)
		out, _ := json.Marshal(agent.StreamFrame{Type: agent.FrameStdout, Data: "echo:" + inFrame.Data})
		_, _ = conn.Write(append(out, '\n'))
		exitFrame, _ := json.Marshal(agent.StreamFrame{Type: agent.FrameExit, ExitCode: 0})
		_, _ = conn.Write(append(exitFrame, '\n'))
	}()

	realDriver := NewDriver(Config{})
	consoleInst := &runtime.SandboxInstance{
		ID:     "sb-console",
		Kind:   runtime.KindFirecracker,
		Handle: runtime.RuntimeHandle{VsockPath: sockPath},
	}
	rw, err := realDriver.OpenConsole(ctx, consoleInst, runtime.ConsoleOpts{Rows: 40, Cols: 120, AttachStdin: true})
	if err != nil {
		t.Fatalf("OpenConsole failed: %v", err)
	}
	defer rw.Close()
	if _, err := rw.Write([]byte("hi")); err != nil {
		t.Fatalf("console write failed: %v", err)
	}
	out, err := io.ReadAll(rw)
	if err != nil {
		t.Fatalf("console read failed: %v", err)
	}
	if !strings.Contains(string(out), "echo:hi") {
		t.Fatalf("unexpected console output: %q", string(out))
	}
}

func TestExportTemplate(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	src := filepath.Join(tmpDir, "rootfs.ext4")
	dst := filepath.Join(tmpDir, "exports", "tpl.ext4")
	payload := []byte("ext4-template-content-0123456789")
	if err := os.WriteFile(src, payload, 0644); err != nil {
		t.Fatalf("write src: %v", err)
	}

	d := NewDriver(Config{
		ProcessAlive: func(pid int) bool { return pid == 999 },
	})

	// Refuse export while running
	liveInst := &runtime.SandboxInstance{
		ID:         "live",
		Kind:       runtime.KindFirecracker,
		RootfsPath: src,
		Handle:     runtime.RuntimeHandle{PID: 999},
	}
	if _, err := d.ExportTemplate(ctx, liveInst, runtime.ExportDest{OutputPath: dst}); err == nil {
		t.Fatalf("expected error exporting running sandbox")
	}

	// Succeed while stopped
	stoppedInst := &runtime.SandboxInstance{
		ID:         "stopped",
		Kind:       runtime.KindFirecracker,
		RootfsPath: src,
		Handle:     runtime.RuntimeHandle{PID: 0},
	}
	res, err := d.ExportTemplate(ctx, stoppedInst, runtime.ExportDest{OutputPath: dst})
	if err != nil {
		t.Fatalf("ExportTemplate failed: %v", err)
	}
	wantSum := sha256.Sum256(payload)
	wantDigest := "sha256:" + hex.EncodeToString(wantSum[:])
	if res.Path != dst || res.Format != "ext4" || res.SizeBytes != int64(len(payload)) || res.Digest != wantDigest {
		t.Fatalf("unexpected export result: %+v (want digest %s)", res, wantDigest)
	}
}

func TestSuspendAndResume(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	api := &fakeAPIClient{writeSnapFiles: true}
	proc := newFakeProcess(3333, filepath.Join(tmpDir, "sb-sr", "fc.sock"), "")
	launcher := &fakeLauncher{nextProc: proc}

	d := NewDriver(Config{
		WorkDir:          tmpDir,
		Launcher:         launcher,
		APIClientFactory: func(string) APIClient { return api },
		WaitForSocket:    func(string, time.Duration) error { return nil },
	})
	d.trackProcess("sb-sr", proc)

	inst := &runtime.SandboxInstance{
		ID:     "sb-sr",
		Kind:   runtime.KindFirecracker,
		Handle: runtime.RuntimeHandle{PID: 3333, SocketPath: filepath.Join(tmpDir, "sb-sr", "fc.sock")},
	}

	snapDir := filepath.Join(tmpDir, "snap")
	sr, err := d.Suspend(ctx, inst, runtime.SuspendDest{Dir: snapDir})
	if err != nil {
		t.Fatalf("Suspend failed: %v", err)
	}
	if !api.paused || sr.SizeBytes != int64(len("snap-state")+len("mem-bytes-12345")) {
		t.Fatalf("unexpected suspend result: %+v (paused=%v)", sr, api.paused)
	}
	st, err := d.Status(ctx, inst)
	if err != nil || !st.Paused {
		t.Fatalf("expected paused state after Suspend, got %+v, %v", st, err)
	}

	// Snapshot failure resumes VM best-effort
	failAPI := &fakeAPIClient{snapshotErr: errors.New("disk full")}
	dFail := NewDriver(Config{
		APIClientFactory: func(string) APIClient { return failAPI },
	})
	if _, err := dFail.Suspend(ctx, inst, runtime.SuspendDest{Dir: snapDir}); err == nil {
		t.Fatalf("expected Suspend error on snapshot failure")
	}
	if !failAPI.paused || !failAPI.resumed {
		t.Fatalf("expected pause + best-effort resume rollback, got paused=%v resumed=%v", failAPI.paused, failAPI.resumed)
	}

	// Resume
	spec := runtime.SandboxSpec{ID: "sb-sr", Kind: runtime.KindFirecracker}
	handle, err := d.Resume(ctx, spec, runtime.SuspendDest{Dir: snapDir}, &runtime.NetAttachment{TAPName: "tap9"})
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if handle.PID != 3333 || api.loadSnapParams == nil || !api.loadSnapParams.ResumeVM || len(api.loadSnapParams.NetworkOverrides) != 1 || api.loadSnapParams.VsockOverride == nil {
		t.Fatalf("unexpected resume state: handle=%+v params=%+v", handle, api.loadSnapParams)
	}
	st, err = d.Status(ctx, inst)
	if err != nil || !st.Running {
		t.Fatalf("expected running state after Resume, got %+v, %v", st, err)
	}
}
