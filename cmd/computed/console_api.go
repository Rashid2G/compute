package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/coder/websocket"
)

type resizableConsole interface {
	Resize(rows, cols uint16) error
}

const (
	defaultConsoleRows uint16 = 24
	defaultConsoleCols uint16 = 80
)

func parseConsoleDimension(raw string, fallback uint16) uint16 {
	if raw == "" {
		return fallback
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val <= 0 || val > 65535 {
		return fallback
	}
	return uint16(val)
}

func buildConsoleSandboxInstance(v *db.VM, kind cruntime.Kind) *cruntime.SandboxInstance {
	id := v.InternalID
	if id == "" {
		id = v.ID
	}
	inst := &cruntime.SandboxInstance{
		ID:         id,
		Kind:       kind,
		RootfsPath: v.RootfsPath,
		Handle: cruntime.RuntimeHandle{
			PID:        v.PID,
			SocketPath: v.SocketPath,
		},
	}
	if v.DiskPath != "" {
		inst.Dir = filepath.Dir(v.DiskPath)
	}
	if v.RuntimeConfigJSON != "" {
		inst.Metadata = map[string]string{
			"runtime_config_json": v.RuntimeConfigJSON,
		}
	}
	return inst
}

// handleVMConsole upgrades GET /api/v1/vms/<id>/console (and /api/v1/sandboxes/<id>/console)
// to a bidirectional WebSocket stream backed by sandboxSvc.OpenConsole.
func (s *Server) handleVMConsole(w http.ResponseWriter, r *http.Request, v *db.VM) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if v == nil {
		httpError(w, "sandbox not found", http.StatusNotFound)
		return
	}
	if !v.Status.IsActiveRunning() {
		httpError(w, "sandbox is not running", http.StatusConflict)
		return
	}
	var (
		stream io.ReadWriteCloser
		err    error
	)
	if vm.IsRemoteVM(v) {
		if s.workers == nil {
			httpError(w, "worker registry unavailable", http.StatusServiceUnavailable)
			return
		}
		if _, ok := s.workers.Get(v.WorkerID); !ok {
			httpError(w, "worker is offline", http.StatusConflict)
			return
		}
		openCtx, openCancel := context.WithTimeout(r.Context(), 15*time.Second)
		stream, err = s.workers.OpenConsole(openCtx, v.WorkerID, scheduler.WorkerConsoleOptions{
			VMID:        s.remoteVMTargetID(v),
			Rows:        parseConsoleDimension(r.URL.Query().Get("rows"), defaultConsoleRows),
			Cols:        parseConsoleDimension(r.URL.Query().Get("cols"), defaultConsoleCols),
			Term:        r.URL.Query().Get("term"),
			AttachStdin: true,
		})
		openCancel()
		if err != nil {
			errLower := strings.ToLower(err.Error())
			if errors.Is(err, cruntime.ErrUnsupported) || strings.Contains(errLower, "unsupported") || strings.Contains(errLower, "not implemented") {
				httpError(w, err.Error(), http.StatusNotImplemented)
				return
			}
			httpError(w, "failed to open remote console: "+err.Error(), http.StatusBadGateway)
			return
		}
	} else {
		if s.sandboxSvc == nil {
			httpError(w, "interactive console is unavailable: sandbox runtime service is not configured", http.StatusNotImplemented)
			return
		}

		kind, normErr := cruntime.NormalizeKind(v.Runtime)
		if normErr != nil {
			httpError(w, normErr.Error(), http.StatusBadRequest)
			return
		}

		opts := cruntime.ConsoleOpts{
			Rows:        parseConsoleDimension(r.URL.Query().Get("rows"), defaultConsoleRows),
			Cols:        parseConsoleDimension(r.URL.Query().Get("cols"), defaultConsoleCols),
			AttachStdin: true,
		}
		inst := s.buildDriverSandboxInstance(v, kind)

		stream, err = s.sandboxSvc.OpenConsole(r.Context(), inst, opts)
		if err != nil {
			if errors.Is(err, cruntime.ErrUnsupported) || errors.Is(err, cruntime.ErrNotFound) || errors.Is(err, cruntime.ErrRuntimeUnavailable) {
				httpError(w, err.Error(), http.StatusNotImplemented)
				return
			}
			httpError(w, "failed to open console: "+err.Error(), http.StatusBadGateway)
			return
		}
	}

	wsOpts, ok := s.checkWebSocketOrigin(w, r)
	if !ok {
		_ = stream.Close()
		return
	}
	wsConn, err := websocket.Accept(w, r, wsOpts)
	if err != nil {
		_ = stream.Close()
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	s.touchVMActivity(ctx, v.ID)
	defer func() {
		cancel()
		_ = wsConn.Close(websocket.StatusNormalClosure, "console closed")
	}()

	var writeMu sync.Mutex
	safeWrite := func(msgType websocket.MessageType, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsConn.Write(ctx, msgType, payload)
	}

	s.bridgeConsoleStream(ctx, cancel, wsConn, stream, safeWrite)
}

// bridgeConsoleStream pumps bidirectional I/O between a WebSocket connection and
// a runtime console stream, intercepting JSON resize control frames so they resize
// PTY-backed consoles instead of being written verbatim to stdin.
func (s *Server) bridgeConsoleStream(
	ctx context.Context,
	cancel context.CancelFunc,
	wsConn *websocket.Conn,
	stream io.ReadWriteCloser,
	safeWrite func(websocket.MessageType, []byte) error,
) {
	var closeStreamOnce sync.Once
	closeStream := func() {
		closeStreamOnce.Do(func() {
			_ = stream.Close()
		})
	}
	defer closeStream()

	go func() {
		<-ctx.Done()
		closeStream()
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	// Outbound: runtime console stream -> WebSocket binary frames.
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 4096)
		for {
			n, rErr := stream.Read(buf)
			if n > 0 {
				if wErr := safeWrite(websocket.MessageBinary, buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				if ctx.Err() == nil {
					exitCode := 0
					if ec, ok := stream.(interface{ ExitCode() int }); ok {
						exitCode = ec.ExitCode()
					}
					if payload, err := json.Marshal(map[string]any{
						"type": "exit",
						"code": exitCode,
					}); err == nil {
						_ = safeWrite(websocket.MessageText, payload)
					}
					_ = wsConn.Close(websocket.StatusNormalClosure, "console closed")
				}
				return
			}
		}
	}()

	// Inbound: WebSocket binary/text frames -> runtime console stream (with resize control handling).
	go func() {
		defer wg.Done()
		defer cancel()
		resizer, _ := stream.(resizableConsole)
		for {
			msgType, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				return
			}
			if msgType != websocket.MessageBinary && msgType != websocket.MessageText {
				continue
			}
			if len(data) == 0 {
				continue
			}
			if msgType == websocket.MessageText && data[0] == '{' {
				var ctrl struct {
					Type string `json:"type"`
					Cols int    `json:"cols"`
					Rows int    `json:"rows"`
				}
				if jErr := json.Unmarshal(data, &ctrl); jErr == nil && ctrl.Type == "resize" {
					if resizer != nil && ctrl.Cols > 0 && ctrl.Rows > 0 && ctrl.Cols <= 65535 && ctrl.Rows <= 65535 {
						_ = resizer.Resize(uint16(ctrl.Rows), uint16(ctrl.Cols))
					}
					continue
				}
			}
			if _, wErr := stream.Write(data); wErr != nil {
				return
			}
		}
	}()

	wg.Wait()
}
