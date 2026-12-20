package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/coder/websocket"
)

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
	if vm.IsRemoteVM(v) {
		httpError(w, "interactive console streaming is not yet implemented for remote worker sandboxes", http.StatusNotImplemented)
		return
	}
	if s.sandboxSvc == nil {
		httpError(w, "interactive console is unavailable: sandbox runtime service is not configured", http.StatusNotImplemented)
		return
	}

	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}

	opts := cruntime.ConsoleOpts{
		Rows:        parseConsoleDimension(r.URL.Query().Get("rows"), defaultConsoleRows),
		Cols:        parseConsoleDimension(r.URL.Query().Get("cols"), defaultConsoleCols),
		AttachStdin: true,
	}
	inst := s.buildDriverSandboxInstance(v, kind)

	stream, err := s.sandboxSvc.OpenConsole(r.Context(), inst, opts)
	if err != nil {
		if errors.Is(err, cruntime.ErrUnsupported) || errors.Is(err, cruntime.ErrNotFound) || errors.Is(err, cruntime.ErrRuntimeUnavailable) {
			httpError(w, err.Error(), http.StatusNotImplemented)
			return
		}
		httpError(w, "failed to open console: "+err.Error(), http.StatusBadGateway)
		return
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
	var closeStreamOnce sync.Once
	closeStream := func() {
		closeStreamOnce.Do(func() {
			_ = stream.Close()
		})
	}
	defer func() {
		cancel()
		closeStream()
		_ = wsConn.Close(websocket.StatusNormalClosure, "console closed")
	}()

	go func() {
		<-ctx.Done()
		closeStream()
	}()

	var writeMu sync.Mutex
	safeWrite := func(msgType websocket.MessageType, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsConn.Write(ctx, msgType, payload)
	}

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
				return
			}
		}
	}()

	// Inbound: WebSocket binary/text frames -> runtime console stream.
	go func() {
		defer wg.Done()
		defer cancel()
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
			if _, wErr := stream.Write(data); wErr != nil {
				return
			}
		}
	}()

	wg.Wait()
}
