package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/coder/websocket"
)

type fakeConsoleDriver struct {
	kind     cruntime.Kind
	caps     cruntime.Capabilities
	openFunc func(ctx context.Context, inst *cruntime.SandboxInstance, opts cruntime.ConsoleOpts) (io.ReadWriteCloser, error)
	execFunc func(ctx context.Context, inst *cruntime.SandboxInstance, req cruntime.ExecRequest) (cruntime.ExecResult, error)
}

func (f *fakeConsoleDriver) Kind() cruntime.Kind { return f.kind }
func (f *fakeConsoleDriver) Probe(context.Context) cruntime.Capabilities {
	return f.caps
}
func (f *fakeConsoleDriver) Prepare(context.Context, cruntime.SandboxSpec) (*cruntime.PreparedSandbox, error) {
	return nil, cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) Start(context.Context, *cruntime.PreparedSandbox, *cruntime.NetAttachment) (cruntime.RuntimeHandle, error) {
	return cruntime.RuntimeHandle{}, cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) Stop(context.Context, *cruntime.SandboxInstance, time.Duration) error {
	return cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) Delete(context.Context, *cruntime.SandboxInstance) error {
	return cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) Status(context.Context, *cruntime.SandboxInstance) (cruntime.RuntimeState, error) {
	return cruntime.NewRuntimeState(cruntime.StateRunning, 123, "fake"), nil
}
func (f *fakeConsoleDriver) Reconcile(context.Context, []cruntime.SandboxInstance) ([]cruntime.ReconcileEvent, error) {
	return nil, nil
}
func (f *fakeConsoleDriver) Exec(ctx context.Context, inst *cruntime.SandboxInstance, req cruntime.ExecRequest) (cruntime.ExecResult, error) {
	if f.execFunc != nil {
		return f.execFunc(ctx, inst, req)
	}
	return cruntime.ExecResult{}, cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) OpenConsole(ctx context.Context, inst *cruntime.SandboxInstance, opts cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
	if f.openFunc != nil {
		return f.openFunc(ctx, inst, opts)
	}
	return nil, cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) ExportTemplate(context.Context, *cruntime.SandboxInstance, cruntime.ExportDest) (cruntime.ExportResult, error) {
	return cruntime.ExportResult{}, cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) Suspend(context.Context, *cruntime.SandboxInstance, cruntime.SuspendDest) (cruntime.SuspendResult, error) {
	return cruntime.SuspendResult{}, cruntime.ErrUnsupported
}
func (f *fakeConsoleDriver) Resume(context.Context, cruntime.SandboxSpec, cruntime.SuspendDest, *cruntime.NetAttachment) (cruntime.RuntimeHandle, error) {
	return cruntime.RuntimeHandle{}, cruntime.ErrUnsupported
}

type fakePipeConsole struct {
	serverR    *io.PipeReader
	serverW    *io.PipeWriter
	clientR    *io.PipeReader
	clientW    *io.PipeWriter
	once       sync.Once
	resizeMu   sync.Mutex
	resizeRows uint16
	resizeCols uint16
}

func (p *fakePipeConsole) Resize(rows, cols uint16) error {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	p.resizeRows = rows
	p.resizeCols = cols
	return nil
}

func (p *fakePipeConsole) lastResize() (uint16, uint16) {
	p.resizeMu.Lock()
	defer p.resizeMu.Unlock()
	return p.resizeRows, p.resizeCols
}

func newFakePipeConsole() *fakePipeConsole {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	return &fakePipeConsole{
		serverR: outR,
		serverW: inW,
		clientR: inR,
		clientW: outW,
	}
}

func (p *fakePipeConsole) Read(b []byte) (int, error)  { return p.serverR.Read(b) }
func (p *fakePipeConsole) Write(b []byte) (int, error) { return p.serverW.Write(b) }
func (p *fakePipeConsole) Close() error {
	p.once.Do(func() {
		_ = p.serverR.Close()
		_ = p.serverW.Close()
		_ = p.clientR.Close()
		_ = p.clientW.Close()
	})
	return nil
}

func TestMigrationNotImplementedForNonFirecrackerRuntimes(t *testing.T) {
	s := &Server{}
	for _, rt := range []string{"qemu", "podman", "QEMU"} {
		t.Run(rt, func(t *testing.T) {
			v := &db.VM{
				ID:      "vm-" + strings.ToLower(rt),
				Name:    "vm-" + strings.ToLower(rt),
				Runtime: rt,
				Status:  db.StatusStopped,
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/vms/"+v.ID+"/migrate", strings.NewReader(`{"target_worker_id":"w2"}`))
			rec := httptest.NewRecorder()

			s.handleVMMigrate(rec, req, v)

			if rec.Code != http.StatusNotImplemented {
				t.Fatalf("expected 501 Not Implemented for runtime %q, got %d: %s", rt, rec.Code, rec.Body.String())
			}
			want := `cross-node migration is not yet implemented for runtime "` + strings.ToLower(rt) + `" (supported: firecracker)`
			var errResp struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("failed to decode JSON error body %q: %v", rec.Body.String(), err)
			}
			if errResp.Error != want {
				t.Fatalf("expected error %q, got %q", want, errResp.Error)
			}
		})
	}
}

func TestHandleVMConsoleStoppedReturns409(t *testing.T) {
	s := &Server{}
	v := &db.VM{
		ID:      "vm-stopped",
		Name:    "vm-stopped",
		Runtime: "firecracker",
		Status:  db.StatusStopped,
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/vms/vm-stopped/console", nil)
	rec := httptest.NewRecorder()

	s.handleVMConsole(rec, req, v)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sandbox is not running") {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestHandleVMConsoleUnsupportedReturns501(t *testing.T) {
	t.Run("nil sandboxSvc", func(t *testing.T) {
		s := &Server{}
		v := &db.VM{
			ID:      "vm-run",
			Name:    "vm-run",
			Runtime: "firecracker",
			Status:  db.StatusRunning,
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/vms/vm-run/console", nil)
		rec := httptest.NewRecorder()

		s.handleVMConsole(rec, req, v)

		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("expected 501 Not Implemented, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("driver does not support console", func(t *testing.T) {
		drv := &fakeConsoleDriver{
			kind: cruntime.KindPodman,
			caps: cruntime.Capabilities{
				Kind:            cruntime.KindPodman,
				Available:       true,
				SupportsConsole: false,
			},
		}
		s := &Server{sandboxSvc: sandbox.NewService(cruntime.NewRegistry(drv))}
		v := &db.VM{
			ID:      "ctr-1",
			Name:    "ctr-1",
			Runtime: "podman",
			Status:  db.StatusRunning,
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes/ctr-1/console", nil)
		rec := httptest.NewRecorder()

		s.handleVMConsole(rec, req, v)

		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("expected 501 Not Implemented, got %d: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("remote sandbox returns 501", func(t *testing.T) {
		drv := &fakeConsoleDriver{
			kind: cruntime.KindFirecracker,
			caps: cruntime.Capabilities{
				Kind:            cruntime.KindFirecracker,
				Available:       true,
				SupportsConsole: true,
			},
		}
		s := &Server{sandboxSvc: sandbox.NewService(cruntime.NewRegistry(drv))}
		v := &db.VM{
			ID:       "vm-remote",
			Name:     "vm-remote",
			Runtime:  "firecracker",
			Status:   db.StatusRunning,
			WorkerID: "nod_worker_1",
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/vms/vm-remote/console", nil)
		rec := httptest.NewRecorder()

		s.handleVMConsole(rec, req, v)

		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("expected 501 Not Implemented, got %d: %s", rec.Code, rec.Body.String())
		}
	})
}

func TestHandleVMConsoleBidirectionalWebSocket(t *testing.T) {
	pipe := newFakePipeConsole()
	defer pipe.Close()

	var gotOpts cruntime.ConsoleOpts
	var gotInstID string
	drv := &fakeConsoleDriver{
		kind: cruntime.KindFirecracker,
		caps: cruntime.Capabilities{
			Kind:            cruntime.KindFirecracker,
			Available:       true,
			SupportsConsole: true,
		},
		openFunc: func(_ context.Context, inst *cruntime.SandboxInstance, opts cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
			gotInstID = inst.ID
			gotOpts = opts
			return pipe, nil
		},
	}

	s := &Server{sandboxSvc: sandbox.NewService(cruntime.NewRegistry(drv))}
	v := &db.VM{
		ID:         "vm-live",
		InternalID: "internal-live",
		Name:       "vm-live",
		Runtime:    "firecracker",
		Status:     db.StatusRunning,
		PID:        4242,
		SocketPath: "/tmp/fc.sock",
	}

	// Echo goroutine simulating the guest PTY.
	echoDone := make(chan struct{})
	go func() {
		defer close(echoDone)
		buf := make([]byte, 256)
		for {
			n, err := pipe.clientR.Read(buf)
			if n > 0 {
				if _, wErr := pipe.clientW.Write(append([]byte("pty:"), buf[:n]...)); wErr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleVMConsole(w, r, v)
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/vms/vm-live/console?rows=40&cols=120"
	conn, resp, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed (resp=%v): %v", resp, err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")

	if gotInstID != "internal-live" {
		t.Fatalf("expected instance id internal-live, got %q", gotInstID)
	}
	if gotOpts.Rows != 40 || gotOpts.Cols != 120 || !gotOpts.AttachStdin {
		t.Fatalf("unexpected ConsoleOpts: %+v", gotOpts)
	}

	// Resize control frame must call Resize() and NOT be written to stdin.
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":132,"rows":50}`)); err != nil {
		t.Fatalf("write resize frame failed: %v", err)
	}
	// Follow with a normal text frame so we know the resize frame was processed first.
	if err := conn.Write(ctx, websocket.MessageText, []byte("uname -a\n")); err != nil {
		t.Fatalf("write text frame failed: %v", err)
	}
	msgType, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read response frame 1 failed: %v", err)
	}
	if msgType != websocket.MessageBinary || string(data) != "pty:uname -a\n" {
		t.Fatalf("unexpected frame 1 (resize JSON leaked into stdin?): type=%v data=%q", msgType, string(data))
	}
	if r, c := pipe.lastResize(); r != 50 || c != 132 {
		t.Fatalf("expected Resize(50, 132), got (%d, %d)", r, c)
	}

	// Binary frame round-trip.
	if err := conn.Write(ctx, websocket.MessageBinary, []byte{0x03, 0x04, 'x'}); err != nil {
		t.Fatalf("write binary frame failed: %v", err)
	}
	msgType, data, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read response frame 2 failed: %v", err)
	}
	if msgType != websocket.MessageBinary || string(data) != "pty:\x03\x04x" {
		t.Fatalf("unexpected frame 2: type=%v data=%q", msgType, string(data))
	}

	_ = conn.Close(websocket.StatusNormalClosure, "bye")
	_ = pipe.Close()

	select {
	case <-echoDone:
	case <-time.After(2 * time.Second):
		t.Fatal("echo goroutine did not exit after console close")
	}
}

func TestPodmanContainerAttachViaTerminalAndSSH(t *testing.T) {
	store, err := db.NewStore(t.TempDir() + "/vms.sqlite")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer store.Close()

	ctr := &db.VM{
		ID:         "ctr-attach",
		InternalID: "ins_ctr_attach",
		OwnerID:    "default",
		Name:       "ctr-attach",
		Runtime:    "podman",
		Status:     db.StatusRunning,
		IPAddress:  "", // Containers must attach even without an SSH IP address.
		VCPUs:      1,
		MemoryMB:   512,
	}
	if err := store.SaveVM(context.Background(), ctr); err != nil {
		t.Fatalf("save container vm: %v", err)
	}

	var pipeMu sync.Mutex
	var activePipe *fakePipeConsole
	drv := &fakeConsoleDriver{
		kind: cruntime.KindPodman,
		caps: cruntime.Capabilities{
			Available:       true,
			SupportsConsole: true,
		},
		openFunc: func(_ context.Context, _ *cruntime.SandboxInstance, _ cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
			p := newFakePipeConsole()
			pipeMu.Lock()
			activePipe = p
			pipeMu.Unlock()
			go func() {
				buf := make([]byte, 256)
				for {
					n, rErr := p.clientR.Read(buf)
					if n > 0 {
						_, _ = p.clientW.Write(append([]byte("ctr:"), buf[:n]...))
					}
					if rErr != nil {
						return
					}
				}
			}()
			return p, nil
		},
		execFunc: func(_ context.Context, _ *cruntime.SandboxInstance, req cruntime.ExecRequest) (cruntime.ExecResult, error) {
			return cruntime.ExecResult{
				Stdout:   []byte("exec:" + strings.Join(req.Command, " ") + "\n"),
				ExitCode: 0,
			}, nil
		},
	}

	s := &Server{
		store:      store,
		sandboxSvc: sandbox.NewService(cruntime.NewRegistry(drv)),
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/terminal") {
			s.handleVMTerminal(w, r, "ctr-attach")
			return
		}
		if strings.HasSuffix(r.URL.Path, "/ssh") {
			s.handleVMSSH(w, r, "ctr-attach")
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. GUI terminal endpoint (/api/v1/vms/<id>/terminal) attaches to container console PTY.
	t.Run("gui_terminal_attaches_to_podman", func(t *testing.T) {
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/vms/ctr-attach/terminal?cols=100&rows=30"
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial terminal ws: %v", err)
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		// Banner text message
		_, banner, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read banner: %v", err)
		}
		if !strings.Contains(string(banner), "Attaching interactive shell to container") {
			t.Fatalf("unexpected banner: %q", string(banner))
		}

		// Resize + interactive input
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":110,"rows":35}`)); err != nil {
			t.Fatalf("write resize: %v", err)
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte("id\n")); err != nil {
			t.Fatalf("write input: %v", err)
		}
		msgType, out, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read output: %v", err)
		}
		if msgType != websocket.MessageBinary || string(out) != "ctr:id\n" {
			t.Fatalf("unexpected terminal output: type=%v data=%q", msgType, string(out))
		}
		pipeMu.Lock()
		p := activePipe
		pipeMu.Unlock()
		if r, c := p.lastResize(); r != 35 || c != 110 {
			t.Fatalf("expected Resize(35, 110), got (%d, %d)", r, c)
		}
	})

	// 2. SSH endpoint (/api/v1/vms/<id>/ssh) executes commands in container via podman exec.
	t.Run("ssh_command_execs_in_podman", func(t *testing.T) {
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/vms/ctr-attach/ssh?cmd=whoami"
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial ssh ws: %v", err)
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")

		_, out, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read exec output: %v", err)
		}
		if !strings.Contains(string(out), "exec:/bin/sh -c whoami") {
			t.Fatalf("unexpected exec output: %q", string(out))
		}
		_, exitFrame, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read exit frame: %v", err)
		}
		if !strings.Contains(string(exitFrame), `"type":"exit"`) || !strings.Contains(string(exitFrame), `"code":0`) {
			t.Fatalf("unexpected exit frame: %q", string(exitFrame))
		}
	})
}
