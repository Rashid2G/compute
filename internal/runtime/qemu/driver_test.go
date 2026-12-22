package qemu

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/runtime"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	fn    func(name string, args []string) ([]byte, error)
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(name, args)
	}
	return nil, nil
}

func (f *fakeRunner) lastCall() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return nil
	}
	return f.calls[len(f.calls)-1]
}

type fakeProc struct {
	pid    int
	exited chan struct{}
	once   sync.Once
	mu     sync.Mutex
	err    error
	stderr string
	killed bool
}

func newFakeProc(pid int) *fakeProc {
	return &fakeProc{
		pid:    pid,
		exited: make(chan struct{}),
	}
}

func (p *fakeProc) exit(err error, stderr string) {
	p.once.Do(func() {
		p.mu.Lock()
		p.err = err
		p.stderr = stderr
		p.mu.Unlock()
		close(p.exited)
	})
}

func (p *fakeProc) PID() int                { return p.pid }
func (p *fakeProc) Exited() <-chan struct{} { return p.exited }
func (p *fakeProc) Wait() error {
	<-p.exited
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}
func (p *fakeProc) Signal(_ syscall.Signal) error { return nil }
func (p *fakeProc) Kill() error {
	p.mu.Lock()
	p.killed = true
	p.mu.Unlock()
	p.exit(errors.New("killed"), "")
	return nil
}
func (p *fakeProc) Stderr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stderr
}

type fakeStarter struct {
	mu       sync.Mutex
	requests []LaunchRequest
	fn       func(req LaunchRequest, attempt int) (ProcessHandle, error)
}

func (s *fakeStarter) Start(_ context.Context, req LaunchRequest) (ProcessHandle, error) {
	s.mu.Lock()
	attempt := len(s.requests)
	copied := LaunchRequest{
		Binary:     req.Binary,
		Args:       slices.Clone(req.Args),
		ExtraFiles: slices.Clone(req.ExtraFiles),
		LogPath:    req.LogPath,
	}
	s.requests = append(s.requests, copied)
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		return fn(copied, attempt)
	}
	return newFakeProc(4000 + attempt), nil
}

type fakeAgentClient struct {
	req  agent.Request
	resp *agent.Response
	err  error
}

func (f *fakeAgentClient) Exec(_ context.Context, req agent.Request) (*agent.Response, error) {
	f.req = req
	return f.resp, f.err
}

func startMockQMPServer(t *testing.T, handler func(cmd string) (any, *qmpError, []string)) (string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qmp-test-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	sockPath := filepath.Join(dir, "qmp.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen qmp: %v", err)
	}

	stop := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-stop:
					return
				default:
					return
				}
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte(`{"QMP":{"version":{"qemu":{"micro":2,"minor":2,"major":8}},"capabilities":[]}}` + "\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadBytes('\n')
					if err != nil {
						return
					}
					var cmd qmpCommand
					if err := json.Unmarshal(line, &cmd); err != nil {
						_, _ = c.Write([]byte(`{"error":{"class":"GenericError","desc":"bad json"}}` + "\r\n"))
						continue
					}
					if cmd.Execute == "qmp_capabilities" {
						_, _ = c.Write([]byte(`{"return":{}}` + "\r\n"))
						continue
					}
					ret, qerr, events := handler(cmd.Execute)
					for _, ev := range events {
						_, _ = c.Write([]byte(ev + "\r\n"))
					}
					if qerr != nil {
						b, _ := json.Marshal(map[string]any{"error": qerr})
						_, _ = c.Write(append(b, '\r', '\n'))
						continue
					}
					if ret == nil {
						ret = map[string]any{}
					}
					b, _ := json.Marshal(map[string]any{"return": ret})
					_, _ = c.Write(append(b, '\r', '\n'))
				}
			}(conn)
		}
	}()

	return sockPath, func() {
		close(stop)
		_ = ln.Close()
		_ = os.RemoveAll(dir)
	}
}

// parseISO9660Files reads sector 16 PVD and extracts root-directory files by Rock Ridge NM name.
func parseISO9660Files(t *testing.T, iso []byte) (label string, files map[string][]byte) {
	t.Helper()
	if len(iso) < 21*isoSectorSize {
		t.Fatalf("ISO too small: %d bytes", len(iso))
	}
	pvd := iso[isoPVDSector*isoSectorSize : (isoPVDSector+1)*isoSectorSize]
	if pvd[0] != 1 || string(pvd[1:6]) != "CD001" {
		t.Fatalf("invalid PVD header: type=%d id=%q", pvd[0], string(pvd[1:6]))
	}
	label = strings.TrimSpace(string(pvd[40:72]))
	rootExtent := binary.LittleEndian.Uint32(pvd[156+2 : 156+6])
	rootLen := binary.LittleEndian.Uint32(pvd[156+10 : 156+14])
	files = make(map[string][]byte)

	dirStart := int(rootExtent) * isoSectorSize
	dirEnd := dirStart + int(rootLen)
	off := dirStart
	for off < dirEnd {
		recLen := int(iso[off])
		if recLen == 0 {
			// Advance to next sector boundary.
			next := ((off / isoSectorSize) + 1) * isoSectorSize
			off = next
			continue
		}
		rec := iso[off : off+recLen]
		extent := binary.LittleEndian.Uint32(rec[2:6])
		dataLen := binary.LittleEndian.Uint32(rec[10:14])
		flags := rec[25]
		fiLen := int(rec[32])
		fiEnd := 33 + fiLen
		suStart := fiEnd
		if fiLen%2 == 0 {
			suStart++
		}

		// Parse Rock Ridge NM entries if present.
		name := ""
		for p := suStart; p+4 <= len(rec); {
			sig := string(rec[p : p+2])
			eLen := int(rec[p+2])
			if eLen < 4 || p+eLen > len(rec) {
				break
			}
			if sig == "NM" && eLen >= 5 {
				name += string(rec[p+5 : p+eLen])
			}
			p += eLen
		}
		if name == "" {
			name = string(rec[33:fiEnd])
		}
		if flags&0x02 == 0 { // regular file
			fStart := int(extent) * isoSectorSize
			fEnd := fStart + int(dataLen)
			files[name] = append([]byte(nil), iso[fStart:fEnd]...)
		}
		off += recLen
	}
	return label, files
}

func TestCIDRegistry(t *testing.T) {
	reg := NewCIDRegistry()

	c1, err := reg.Allocate("vm-1")
	if err != nil || c1 != 3 {
		t.Fatalf("first CID = %d, err = %v (want 3, nil)", c1, err)
	}
	c1Again, err := reg.Allocate("vm-1")
	if err != nil || c1Again != 3 {
		t.Fatalf("repeat allocate CID = %d, err = %v (want 3, nil)", c1Again, err)
	}
	c2, err := reg.Allocate("vm-2")
	if err != nil || c2 != 4 {
		t.Fatalf("second CID = %d, err = %v (want 4, nil)", c2, err)
	}

	// Collision reallocation skips the collided CID permanently.
	newC1, err := reg.ReallocateAfterCollision("vm-1")
	if err != nil || newC1 == 3 || newC1 == 4 {
		t.Fatalf("reallocated CID = %d, err = %v (want >= 5)", newC1, err)
	}
	reg.Release("vm-1")
	c3, err := reg.Allocate("vm-3")
	if err != nil || c3 == 3 || c3 == 4 {
		t.Fatalf("CID after collision/release = %d, err = %v (must not reuse collided 3 or active 4)", c3, err)
	}

	if err := reg.Reserve("vm-4", 4); !errors.Is(err, ErrCIDInUse) {
		t.Fatalf("expected ErrCIDInUse reserving active CID 4, got %v", err)
	}

	// Concurrent allocations never collide.
	var wg sync.WaitGroup
	seen := make(map[uint32]string)
	var mu sync.Mutex
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := fmt.Sprintf("concurrent-%d", n)
			cid, err := reg.Allocate(id)
			if err != nil {
				t.Errorf("Allocate(%s): %v", id, err)
				return
			}
			mu.Lock()
			if prev, exists := seen[cid]; exists {
				t.Errorf("CID collision %d between %s and %s", cid, prev, id)
			}
			seen[cid] = id
			mu.Unlock()
		}(i)
	}
	wg.Wait()
}

func TestQCow2ManagerRefcountingAndScan(t *testing.T) {
	base := "/images/ubuntu-24.04.qcow2"
	ov1 := "/sandboxes/sb-1/disk.qcow2"
	ov2 := "/sandboxes/sb-2/disk.qcow2"

	runner := &fakeRunner{
		fn: func(_ string, args []string) ([]byte, error) {
			if len(args) > 0 && args[0] == "info" {
				return json.Marshal(map[string]string{
					"full-backing-filename": base,
				})
			}
			return nil, nil
		},
	}

	mgr := NewQCow2Manager("qemu-img", runner)
	ctx := context.Background()

	if err := mgr.CreateOverlay(ctx, base, ov1, 20480); err != nil {
		t.Fatalf("CreateOverlay ov1: %v", err)
	}
	wantCreate := []string{"qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", base, ov1, "20480M"}
	if !slices.Equal(runner.lastCall(), wantCreate) {
		t.Fatalf("unexpected qemu-img create argv: got %v, want %v", runner.lastCall(), wantCreate)
	}

	if err := mgr.CreateOverlay(ctx, base, ov2, 0); err != nil {
		t.Fatalf("CreateOverlay ov2: %v", err)
	}
	if got := mgr.RefCount(base); got != 2 {
		t.Fatalf("RefCount(base) = %d, want 2", got)
	}
	if err := mgr.CanDeleteBase(base); err == nil {
		t.Fatalf("expected CanDeleteBase to reject deletion while refcount=2")
	}

	mgr.UnregisterOverlay(ov1)
	if got := mgr.RefCount(base); got != 1 {
		t.Fatalf("RefCount(base) after unregister ov1 = %d, want 1", got)
	}
	if err := mgr.CanDeleteBase(base); err == nil {
		t.Fatalf("expected CanDeleteBase to reject deletion while refcount=1")
	}

	mgr.UnregisterOverlay(ov2)
	if got := mgr.RefCount(base); got != 0 {
		t.Fatalf("RefCount(base) after unregister ov2 = %d, want 0", got)
	}
	if err := mgr.CanDeleteBase(base); err != nil {
		t.Fatalf("expected CanDeleteBase to allow deletion when refcount=0, got %v", err)
	}

	// ScanOverlays discovers backing file via `qemu-img info --output=json`.
	if err := mgr.ScanOverlays(ctx, []string{"/sandboxes/sb-3/disk.qcow2"}); err != nil {
		t.Fatalf("ScanOverlays: %v", err)
	}
	if got := mgr.RefCount(base); got != 1 {
		t.Fatalf("RefCount(base) after scan = %d, want 1", got)
	}

	// Flag injection rejected.
	if err := mgr.CreateOverlay(ctx, "-evil", ov1, 0); err == nil {
		t.Fatalf("expected error for base path starting with '-'")
	}
}

func TestGenerateSeedISO(t *testing.T) {
	tmp := t.TempDir()
	agentBin := filepath.Join(tmp, "compute-agent")
	fakeAgentBytes := []byte("\x7fELF-fake-compute-agent-binary-payload-0123456789")
	if err := os.WriteFile(agentBin, fakeAgentBytes, 0o755); err != nil {
		t.Fatalf("write fake agent: %v", err)
	}

	isoPath := filepath.Join(tmp, "cidata.iso")
	err := GenerateSeedISO(isoPath, CloudInitConfig{
		InstanceID:      "sb-qemu-01",
		Hostname:        "dev-box",
		Username:        "ubuntu",
		SSHPublicKey:    "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest user@host",
		StartupScript:   "#!/bin/sh\necho booted > /tmp/booted\n",
		AgentBinaryPath: agentBin,
		AgentPort:       1024,
		StaticIP:        "10.0.2.15/24",
		Gateway:         "10.0.2.2",
		DNSServers:      []string{"1.1.1.1", "8.8.8.8"},
		MAC:             "52:54:00:12:34:56",
	})
	if err != nil {
		t.Fatalf("GenerateSeedISO: %v", err)
	}

	raw, err := os.ReadFile(isoPath)
	if err != nil {
		t.Fatalf("read iso: %v", err)
	}
	label, files := parseISO9660Files(t, raw)
	if label != "CIDATA" {
		t.Fatalf("volume label = %q, want CIDATA", label)
	}

	meta := string(files["meta-data"])
	if !strings.Contains(meta, "instance-id: 'sb-qemu-01'") || !strings.Contains(meta, "local-hostname: 'dev-box'") {
		t.Fatalf("unexpected meta-data:\n%s", meta)
	}

	user := string(files["user-data"])
	for _, want := range []string{
		"#cloud-config",
		"hostname: 'dev-box'",
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest user@host",
		"/mnt/cidata/compute-agent",
		"/var/lib/compute/startup.sh",
		"echo booted > /tmp/booted",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("user-data missing %q:\n%s", want, user)
		}
	}

	netCfg := string(files["network-config"])
	for _, want := range []string{
		"version: 2",
		"52:54:00:12:34:56",
		"10.0.2.15/24",
		"10.0.2.2",
		"1.1.1.1",
	} {
		if !strings.Contains(netCfg, want) {
			t.Errorf("network-config missing %q:\n%s", want, netCfg)
		}
	}

	gotAgent, ok := files["compute-agent"]
	if !ok {
		t.Fatalf("embedded compute-agent missing from ISO (files: %v)", files)
	}
	if !bytes.Equal(gotAgent, fakeAgentBytes) {
		t.Fatalf("embedded compute-agent bytes mismatch: got %q, want %q", gotAgent, fakeAgentBytes)
	}
}

func TestQMPClientRoundtrip(t *testing.T) {
	var seen []string
	sockPath, cleanup := startMockQMPServer(t, func(cmd string) (any, *qmpError, []string) {
		seen = append(seen, cmd)
		switch cmd {
		case "query-status":
			return map[string]any{"running": true, "singlestep": false, "status": "running"}, nil,
				[]string{`{"event":"RESUME","timestamp":{"seconds":1,"microseconds":0}}`}
		case "system_powerdown", "quit":
			return map[string]any{}, nil, nil
		default:
			return nil, &qmpError{Class: "CommandNotFound", Desc: "unknown"}, nil
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	qc, err := DialQMP(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialQMP: %v", err)
	}
	defer qc.Close()

	st, err := qc.QueryStatus(ctx)
	if err != nil {
		t.Fatalf("QueryStatus: %v", err)
	}
	if !st.Running || st.Status != "running" {
		t.Fatalf("unexpected QMP status: %+v", st)
	}

	if err := qc.SystemPowerdown(ctx); err != nil {
		t.Fatalf("SystemPowerdown: %v", err)
	}
	if err := qc.Quit(ctx); err != nil {
		t.Fatalf("Quit: %v", err)
	}
	if _, err := qc.Execute(ctx, "bogus", nil); err == nil {
		t.Fatalf("expected error on unknown QMP command")
	}

	want := []string{"query-status", "system_powerdown", "quit", "bogus"}
	if !slices.Equal(seen, want) {
		t.Fatalf("QMP commands seen = %v, want %v", seen, want)
	}
}

func TestParseRuntimeConfig(t *testing.T) {
	rc, err := ParseRuntimeConfig(map[string]string{
		"uefi":     "true",
		"iso_path": "/images/ubuntu.iso",
		"machine":  "q35",
		"display":  "none",
		"emulate":  "true",
		"run_as":   "qemu:qemu",
	})
	if err != nil {
		t.Fatalf("ParseRuntimeConfig valid: %v", err)
	}
	if !rc.UEFI || !rc.Emulate || rc.ISOPath != "/images/ubuntu.iso" || rc.Machine != "q35" || rc.Display != "none" || rc.RunAs != "qemu:qemu" {
		t.Fatalf("unexpected parsed config: %+v", rc)
	}

	invalidCases := []map[string]string{
		{"uefi": "maybe"},
		{"emulate": "nope"},
		{"iso_path": "relative/path.iso"},
		{"iso_path": "/images/bad,format=raw.iso"},
		{"machine": "q35;rm -rf /"},
		{"display": "x11"},
		{"run_as": "-invalid"},
	}
	for _, tc := range invalidCases {
		if _, err := ParseRuntimeConfig(tc); !errors.Is(err, runtime.ErrInvalidSpec) {
			t.Errorf("ParseRuntimeConfig(%v) = %v, want ErrInvalidSpec", tc, err)
		}
	}
}

func TestDriverLifecycleAndCIDCollisionRetry(t *testing.T) {
	workDir := t.TempDir()
	ovmfCode := filepath.Join(workDir, "OVMF_CODE.fd")
	ovmfVars := filepath.Join(workDir, "OVMF_VARS.fd")
	if err := os.WriteFile(ovmfCode, []byte("code"), 0o644); err != nil {
		t.Fatalf("write ovmf code: %v", err)
	}
	if err := os.WriteFile(ovmfVars, []byte("vars"), 0o644); err != nil {
		t.Fatalf("write ovmf vars: %v", err)
	}
	baseImg := filepath.Join(workDir, "base.qcow2")
	if err := os.WriteFile(baseImg, []byte("base"), 0o644); err != nil {
		t.Fatalf("write base img: %v", err)
	}

	runner := &fakeRunner{}
	var qmpCommands []string
	var activeProc *fakeProc
	starter := &fakeStarter{
		fn: func(req LaunchRequest, attempt int) (ProcessHandle, error) {
			p := newFakeProc(5000 + attempt)
			if attempt == 0 {
				// Simulate vhost-vsock CID collision (EADDRINUSE) on first boot.
				go p.exit(errors.New("exit status 1"), "vhost-vsock: unable to set guest cid: Address already in use")
				return p, nil
			}
			activeProc = p
			// Create mock qmp.sock path so waitForQMPSockOrExit succeeds.
			for i, a := range req.Args {
				if a == "-qmp" && i+1 < len(req.Args) {
					sock := strings.TrimPrefix(strings.Split(req.Args[i+1], ",")[0], "unix:")
					_ = os.WriteFile(sock, nil, 0o644)
				}
			}
			return p, nil
		},
	}

	qmpSock, stopQMP := startMockQMPServer(t, func(cmd string) (any, *qmpError, []string) {
		qmpCommands = append(qmpCommands, cmd)
		if cmd == "system_powerdown" && activeProc != nil {
			go activeProc.exit(nil, "")
		}
		if cmd == "query-status" {
			return map[string]any{"running": true, "status": "running"}, nil, nil
		}
		return map[string]any{}, nil, nil
	})
	defer stopQMP()

	makeDummyPipeFile := func(t *testing.T) *os.File {
		t.Helper()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		_ = w.Close()
		return r
	}

	fakeAC := &fakeAgentClient{
		resp: &agent.Response{Status: agent.StatusOK, Stdout: "hello from qemu guest", ExitCode: 0, DurationMS: 12},
	}

	drv := NewDriver(Config{
		WorkDir:        workDir,
		OVMFCodePaths:  []string{ovmfCode},
		OVMFVarsPaths:  []string{ovmfVars},
		SandboxSeccomp: true,
		ProbeFunc: func(context.Context) runtime.Capabilities {
			return runtime.Capabilities{Kind: runtime.KindQEMU, Available: true, SupportsSuspend: true}
		},
		CmdRunner:        runner,
		ProcessStarter:   starter,
		OpenTAPFn:        func(string) (*os.File, error) { return makeDummyPipeFile(t), nil },
		OpenVhostVsockFn: func() (*os.File, error) { return makeDummyPipeFile(t), nil },
		QMPDialFn: func(ctx context.Context, _ string) (QMPConn, error) {
			return DialQMP(ctx, qmpSock)
		},
		AgentClientFactory: func(_, _ uint32) AgentClient { return fakeAC },
		ProcessAlive:       func(int) bool { return false },
		StatFn: func(path string) (os.FileInfo, error) {
			if path == "/dev/vhost-vsock" {
				return os.Stat(ovmfCode)
			}
			return os.Stat(path)
		},
	})

	ctx := context.Background()

	// Probe reports OVMF + vhost-vsock and enables SupportsSuspend.
	caps := drv.Probe(ctx)
	if !caps.Features["ovmf"] || !caps.Features["vhost_vsock"] {
		t.Fatalf("expected ovmf and vhost_vsock features true, got %+v", caps.Features)
	}
	if !caps.SupportsSuspend {
		t.Fatalf("expected SupportsSuspend=true for QEMU driver")
	}

	// Prepare creates overlay + cidata.iso + OVMF_VARS copy + CID.
	prep, err := drv.Prepare(ctx, runtime.SandboxSpec{
		ID:         "sb-q1",
		Name:       "qemu-test",
		Kind:       runtime.KindQEMU,
		VCPUs:      2,
		MemoryMB:   1024,
		RootfsPath: baseImg,
		Metadata: map[string]string{
			"uefi":     "true",
			"iso_path": "/images/install.iso",
			"run_as":   "nobody",
		},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prep.VsockCID != 3 {
		t.Fatalf("initial CID = %d, want 3", prep.VsockCID)
	}
	if drv.QCow2().RefCount(baseImg) != 1 {
		t.Fatalf("expected base image refcount=1 after Prepare")
	}

	// Start retries once on EADDRINUSE and succeeds with new CID != 3.
	handle, err := drv.Start(ctx, prep, &runtime.NetAttachment{TAPName: "tap-q1", MAC: "52:54:00:aa:bb:cc"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(starter.requests) != 2 {
		t.Fatalf("expected 2 launch attempts (1 CID collision retry), got %d", len(starter.requests))
	}
	if handle.VsockCID == 3 {
		t.Fatalf("expected CID to change after EADDRINUSE collision, stayed 3")
	}
	argsStr := strings.Join(starter.requests[1].Args, " ")
	for _, want := range []string{
		"-netdev tap,id=net0,fd=3",
		fmt.Sprintf("vhost-vsock-pci,guest-cid=%d,vhostfd=4", handle.VsockCID),
		"if=pflash,format=raw,readonly=on,file=" + ovmfCode,
		"-cdrom /images/install.iso",
		"-sandbox on",
		"-runas nobody",
	} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("second launch argv missing %q:\n%s", want, argsStr)
		}
	}

	inst := &runtime.SandboxInstance{
		ID:         prep.ID,
		Kind:       runtime.KindQEMU,
		Dir:        prep.Dir,
		RootfsPath: prep.RootfsPath,
		Handle:     handle,
		Metadata:   prep.Metadata,
	}

	// Status reports running via QMP.
	st, err := drv.Status(ctx, inst)
	if err != nil || !st.Running {
		t.Fatalf("Status = %+v, err = %v (want running)", st, err)
	}

	// Reconcile preserves active VM CID.
	events, err := drv.Reconcile(ctx, []runtime.SandboxInstance{*inst})
	if err != nil || len(events) != 1 || events[0].Action != "keep" {
		t.Fatalf("Reconcile = %+v, err = %v (want keep)", events, err)
	}

	// Exec invokes compute-agent client.
	execRes, err := drv.Exec(ctx, inst, runtime.ExecRequest{Command: []string{"echo", "hi"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if string(execRes.Stdout) != "hello from qemu guest" || execRes.ExitCode != 0 {
		t.Fatalf("unexpected ExecResult: %+v", execRes)
	}

	// ExportTemplate refuses running VM.
	if _, err := drv.ExportTemplate(ctx, inst, runtime.ExportDest{OutputPath: filepath.Join(workDir, "out.qcow2")}); err == nil {
		t.Fatalf("expected ExportTemplate to refuse running VM")
	}

	// Suspend pauses vCPUs via QMP stop, and Resume continues via QMP cont.
	if _, err := drv.Suspend(ctx, inst, runtime.SuspendDest{}); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if !slices.Contains(qmpCommands, "stop") {
		t.Fatalf("expected QMP stop during Suspend, saw %v", qmpCommands)
	}
	resumedHandle, err := drv.Resume(ctx, runtime.SandboxSpec{
		ID:       prep.ID,
		Kind:     runtime.KindQEMU,
		RootDir:  prep.Dir,
		Metadata: map[string]string{metaQMPSock: qmpSock, metaSerialSock: handle.ConsolePath},
	}, runtime.SuspendDest{Dir: prep.Dir}, nil)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if !slices.Contains(qmpCommands, "cont") {
		t.Fatalf("expected QMP cont during Resume, saw %v", qmpCommands)
	}
	if resumedHandle.SocketPath != qmpSock || resumedHandle.VsockCID != handle.VsockCID {
		t.Fatalf("unexpected resumed handle: %+v", resumedHandle)
	}

	// Stop sends QMP system_powerdown.
	if err := drv.Stop(ctx, inst, 2*time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !slices.Contains(qmpCommands, "system_powerdown") {
		t.Fatalf("expected graceful QMP system_powerdown, saw %v", qmpCommands)
	}

	// Delete cleans up artifacts, refcount, and CID.
	drv.cfg.QMPDialFn = func(context.Context, string) (QMPConn, error) { return nil, errors.New("stopped") }
	if err := drv.Delete(ctx, inst); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if drv.QCow2().RefCount(baseImg) != 0 {
		t.Fatalf("expected base image refcount=0 after Delete")
	}
	if _, ok := drv.CIDs().Lookup(inst.ID); ok {
		t.Fatalf("expected CID released after Delete")
	}
}

func TestDriverOpenConsoleAndExportTemplate(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "qemu-console-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	defer os.RemoveAll(dir)

	serialSock := filepath.Join(dir, "serial.sock")
	ln, err := net.Listen("unix", serialSock)
	if err != nil {
		t.Fatalf("listen serial: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()

	exportBytes := []byte("standalone-qcow2-content")
	exportPath := filepath.Join(dir, "exported.qcow2")
	runner := &fakeRunner{
		fn: func(_ string, args []string) ([]byte, error) {
			if len(args) == 5 && args[0] == "convert" {
				return nil, os.WriteFile(args[4], exportBytes, 0o644)
			}
			return nil, nil
		},
	}

	drv := NewDriver(Config{
		CmdRunner:    runner,
		ProcessAlive: func(int) bool { return false },
	})
	inst := &runtime.SandboxInstance{
		ID:         "sb-console",
		Kind:       runtime.KindQEMU,
		Dir:        dir,
		RootfsPath: filepath.Join(dir, "disk.qcow2"),
		Handle:     runtime.RuntimeHandle{ConsolePath: serialSock},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Serial console Unix socket roundtrip.
	rw, err := drv.OpenConsole(ctx, inst, runtime.ConsoleOpts{})
	if err != nil {
		t.Fatalf("OpenConsole: %v", err)
	}
	defer rw.Close()

	msg := "ping-serial\n"
	if _, err := rw.Write([]byte(msg)); err != nil {
		t.Fatalf("console write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(rw, buf); err != nil {
		t.Fatalf("console read: %v", err)
	}
	if string(buf) != msg {
		t.Fatalf("console echo = %q, want %q", string(buf), msg)
	}

	// ExportTemplate converts stopped VM and returns SHA-256 + size.
	res, err := drv.ExportTemplate(ctx, inst, runtime.ExportDest{OutputPath: exportPath})
	if err != nil {
		t.Fatalf("ExportTemplate: %v", err)
	}
	sum := sha256.Sum256(exportBytes)
	wantDigest := "sha256:" + hex.EncodeToString(sum[:])
	if res.Digest != wantDigest || res.SizeBytes != int64(len(exportBytes)) || res.Format != "qcow2" {
		t.Fatalf("unexpected ExportResult: %+v (want digest %s, size %d)", res, wantDigest, len(exportBytes))
	}
}

func TestDriverPrepareCloneDisk(t *testing.T) {
	workDir := t.TempDir()
	srcDisk := filepath.Join(workDir, "src-disk.qcow2")
	if err := os.WriteFile(srcDisk, []byte("QFI\xfbcloned-data"), 0o644); err != nil {
		t.Fatalf("write src disk: %v", err)
	}

	var calls [][]string
	runner := &fakeRunner{
		fn: func(_ string, args []string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			if len(args) >= 5 && args[0] == "convert" {
				return nil, os.WriteFile(args[len(args)-1], []byte("QFI\xfbconverted"), 0o644)
			}
			if len(args) >= 4 && args[0] == "info" {
				return []byte(`{"virtual-size": 1073741824}`), nil // 1024 MiB
			}
			return nil, nil
		},
	}

	drv := NewDriver(Config{
		WorkDir:   workDir,
		CmdRunner: runner,
	})

	prep, err := drv.Prepare(context.Background(), runtime.SandboxSpec{
		ID:         "sb-clone-1",
		Name:       "qemu-clone",
		Kind:       runtime.KindQEMU,
		VCPUs:      2,
		MemoryMB:   2048,
		DiskSizeMB: 2048, // larger than 1024 MiB -> triggers resize
		Metadata: map[string]string{
			metaCloneFromDisk: srcDisk,
		},
	})
	if err != nil {
		t.Fatalf("Prepare clone: %v", err)
	}
	if prep.RootfsPath != filepath.Join(workDir, "sb-clone-1", "disk.qcow2") {
		t.Fatalf("unexpected cloned RootfsPath: %q", prep.RootfsPath)
	}
	if _, leaked := prep.Metadata[metaCloneFromDisk]; leaked {
		t.Fatalf("expected %s to be stripped from prepared metadata", metaCloneFromDisk)
	}
	if len(calls) != 3 {
		t.Fatalf("expected 3 qemu-img calls (convert -U, info -U, resize), got %d: %v", len(calls), calls)
	}
	if !slices.Equal(calls[0], []string{"convert", "-U", "-O", "qcow2", srcDisk, prep.RootfsPath}) {
		t.Fatalf("unexpected convert args: %v", calls[0])
	}
	if calls[2][0] != "resize" || calls[2][2] != "2048M" {
		t.Fatalf("unexpected resize args: %v", calls[2])
	}
}
