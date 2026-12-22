package worker

import (
	"context"
	"encoding/base64"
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
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

type fakeWorkerConsoleStream struct {
	serverR    *io.PipeReader
	serverW    *io.PipeWriter
	clientR    *io.PipeReader
	clientW    *io.PipeWriter
	once       sync.Once
	mu         sync.Mutex
	resizeRows uint16
	resizeCols uint16
	resizeCh   chan struct{}
	closed     bool
}

func newFakeWorkerConsoleStream() *fakeWorkerConsoleStream {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	return &fakeWorkerConsoleStream{
		serverR:  outR,
		serverW:  inW,
		clientR:  inR,
		clientW:  outW,
		resizeCh: make(chan struct{}, 1),
	}
}

func (f *fakeWorkerConsoleStream) Read(p []byte) (int, error)  { return f.serverR.Read(p) }
func (f *fakeWorkerConsoleStream) Write(p []byte) (int, error) { return f.serverW.Write(p) }
func (f *fakeWorkerConsoleStream) Resize(rows, cols uint16) error {
	f.mu.Lock()
	f.resizeRows = rows
	f.resizeCols = cols
	f.mu.Unlock()
	select {
	case f.resizeCh <- struct{}{}:
	default:
	}
	return nil
}
func (f *fakeWorkerConsoleStream) lastResize() (uint16, uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resizeRows, f.resizeCols
}
func (f *fakeWorkerConsoleStream) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}
func (f *fakeWorkerConsoleStream) Close() error {
	f.once.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		_ = f.serverR.Close()
		_ = f.serverW.Close()
		_ = f.clientR.Close()
		_ = f.clientW.Close()
	})
	return nil
}

type consoleCapableStubDriver struct {
	*stubWorkerRuntimeDriver
	openFn func(context.Context, *cruntime.SandboxInstance, cruntime.ConsoleOpts) (io.ReadWriteCloser, error)
}

func (d *consoleCapableStubDriver) OpenConsole(ctx context.Context, inst *cruntime.SandboxInstance, opts cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
	if d.openFn != nil {
		return d.openFn(ctx, inst, opts)
	}
	return nil, cruntime.ErrUnsupported
}

func attachTestWSConn(t *testing.T, client *Client) (*websocket.Conn, context.CancelFunc) {
	t.Helper()
	serverConnCh := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		serverConnCh <- conn
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	clientConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		cancel()
		srv.Close()
		t.Fatalf("dial test ws: %v", err)
	}
	var peerConn *websocket.Conn
	select {
	case peerConn = <-serverConnCh:
	case <-time.After(2 * time.Second):
		cancel()
		_ = clientConn.CloseNow()
		srv.Close()
		t.Fatal("timed out waiting for peer ws conn")
	}

	client.mu.Lock()
	client.conn = clientConn
	client.streamCtx = ctx
	client.workerID = "wrk-test-1"
	client.mu.Unlock()

	t.Cleanup(func() {
		cancel()
		_ = clientConn.CloseNow()
		_ = peerConn.CloseNow()
		srv.Close()
	})
	return peerConn, cancel
}

func TestWorkerConsoleOpenDataResizeCloseAndHostControlOff(t *testing.T) {
	stream := newFakeWorkerConsoleStream()
	defer stream.Close()

	var gotOpts cruntime.ConsoleOpts
	drv := &consoleCapableStubDriver{
		stubWorkerRuntimeDriver: &stubWorkerRuntimeDriver{kind: cruntime.KindPodman},
		openFn: func(_ context.Context, _ *cruntime.SandboxInstance, opts cruntime.ConsoleOpts) (io.ReadWriteCloser, error) {
			gotOpts = opts
			return stream, nil
		},
	}

	client, store := newTestWorkerWithSandboxService(t, drv)
	// Console streaming must work even when host control is completely disabled.
	client.Config.HostControlMode = HostControlOff
	if client.Config.AllowsHostShell() {
		t.Fatal("expected AllowsHostShell to be false when HostControlMode=off")
	}

	peerConn, _ := attachTestWSConn(t, client)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	v := &db.VM{
		ID:         "sbx-ctr-1",
		InternalID: "sbx-ctr-1",
		Name:       "ctr-1",
		Runtime:    "podman",
		Status:     db.StatusRunning,
		OwnerID:    "default",
		VCPUs:      1,
		MemoryMB:   512,
	}
	if err := store.SaveVM(ctx, v); err != nil {
		t.Fatalf("save vm: %v", err)
	}

	// Echo stdin back prefixed with "pty:"
	go func() {
		buf := make([]byte, 128)
		for {
			n, rErr := stream.clientR.Read(buf)
			if n > 0 {
				if _, wErr := stream.clientW.Write(append([]byte("pty:"), buf[:n]...)); wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	go client.handleConsoleOpen(ctx, api.WorkerConsoleOpen{
		WorkerMessage: api.WorkerMessage{Version: ProtocolVersion, Type: "worker.console.open"},
		SessionID:     "con_test_1",
		VMID:          "sbx-ctr-1",
		Rows:          0, // verify default 24
		Cols:          0, // verify default 80
		AttachStdin:   true,
	})

	// Expect initial empty ready frame.
	_, raw, err := peerConn.Read(ctx)
	if err != nil {
		t.Fatalf("read ready frame: %v", err)
	}
	var ready api.WorkerConsoleData
	if err := json.Unmarshal(raw, &ready); err != nil {
		t.Fatalf("decode ready frame: %v", err)
	}
	if ready.Type != "worker.console.data" || ready.SessionID != "con_test_1" || ready.Data != "" {
		t.Fatalf("unexpected ready frame: %+v", ready)
	}
	if gotOpts.Rows != 24 || gotOpts.Cols != 80 || !gotOpts.AttachStdin {
		t.Fatalf("expected default ConsoleOpts 24x80 attach=true, got %+v", gotOpts)
	}

	// Send input data -> expect echoed data frame.
	client.handleConsoleData(api.WorkerConsoleData{
		SessionID: "con_test_1",
		Data:      base64.StdEncoding.EncodeToString([]byte("whoami\n")),
	})
	_, raw, err = peerConn.Read(ctx)
	if err != nil {
		t.Fatalf("read echo frame: %v", err)
	}
	var echo api.WorkerConsoleData
	if err := json.Unmarshal(raw, &echo); err != nil {
		t.Fatalf("decode echo frame: %v", err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(echo.Data)
	if string(decoded) != "pty:whoami\n" {
		t.Fatalf("expected pty:whoami\\n, got %q", string(decoded))
	}

	// Resize frame.
	client.handleConsoleResize(api.WorkerConsoleResize{
		SessionID: "con_test_1",
		Rows:      42,
		Cols:      132,
	})
	select {
	case <-stream.resizeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Resize")
	}
	if r, c := stream.lastResize(); r != 42 || c != 132 {
		t.Fatalf("expected Resize(42, 132), got (%d, %d)", r, c)
	}

	// Close frame.
	client.handleConsoleClose(api.WorkerConsoleClose{SessionID: "con_test_1"})
	if !stream.isClosed() {
		t.Fatal("expected underlying stream to be closed after handleConsoleClose")
	}
}

func TestWorkerConsoleMissingAndStoppedVMErrors(t *testing.T) {
	drv := &consoleCapableStubDriver{
		stubWorkerRuntimeDriver: &stubWorkerRuntimeDriver{kind: cruntime.KindPodman},
	}
	client, store := newTestWorkerWithSandboxService(t, drv)
	peerConn, _ := attachTestWSConn(t, client)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Missing VM
	go client.handleConsoleOpen(ctx, api.WorkerConsoleOpen{
		SessionID: "con_missing",
		VMID:      "does-not-exist",
	})
	_, raw, err := peerConn.Read(ctx)
	if err != nil {
		t.Fatalf("read missing close frame: %v", err)
	}
	var closeMissing api.WorkerConsoleClose
	if err := json.Unmarshal(raw, &closeMissing); err != nil {
		t.Fatalf("decode missing close frame: %v", err)
	}
	if closeMissing.Type != "worker.console.close" || closeMissing.SessionID != "con_missing" || closeMissing.Error == "" {
		t.Fatalf("unexpected missing close frame: %+v", closeMissing)
	}

	// 2. Stopped VM
	stopped := &db.VM{
		ID:         "sbx-stopped",
		InternalID: "sbx-stopped",
		Name:       "stopped",
		Runtime:    "podman",
		Status:     db.StatusStopped,
		OwnerID:    "default",
		VCPUs:      1,
		MemoryMB:   512,
	}
	if err := store.SaveVM(ctx, stopped); err != nil {
		t.Fatalf("save stopped vm: %v", err)
	}
	go client.handleConsoleOpen(ctx, api.WorkerConsoleOpen{
		SessionID: "con_stopped",
		VMID:      "sbx-stopped",
	})
	_, raw, err = peerConn.Read(ctx)
	if err != nil {
		t.Fatalf("read stopped close frame: %v", err)
	}
	var closeStopped api.WorkerConsoleClose
	if err := json.Unmarshal(raw, &closeStopped); err != nil {
		t.Fatalf("decode stopped close frame: %v", err)
	}
	if closeStopped.Type != "worker.console.close" || !strings.Contains(closeStopped.Error, "not running") {
		t.Fatalf("expected 'not running' error, got %+v", closeStopped)
	}
}
