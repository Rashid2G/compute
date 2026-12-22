package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
)

type resizableConsoleStream interface {
	Resize(rows, cols uint16) error
}

type closeWriterStream interface {
	CloseWrite() error
}

type clientConsole struct {
	id     string
	stream io.ReadWriteCloser

	writeMu   sync.Mutex
	writeCh   chan []byte
	writeDone bool

	closeOnce sync.Once
	closedCh  chan struct{}
}

func newClientConsole(id string, stream io.ReadWriteCloser) *clientConsole {
	cc := &clientConsole{
		id:       id,
		stream:   stream,
		writeCh:  make(chan []byte, 128),
		closedCh: make(chan struct{}),
	}
	go cc.writeLoop()
	return cc
}

func (cc *clientConsole) enqueueWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	cc.writeMu.Lock()
	if cc.writeDone {
		cc.writeMu.Unlock()
		return
	}
	ch := cc.writeCh
	cc.writeMu.Unlock()

	select {
	case ch <- data:
	case <-cc.closedCh:
	}
}

func (cc *clientConsole) markRemoteEOF() {
	cc.writeMu.Lock()
	if !cc.writeDone {
		cc.writeDone = true
		close(cc.writeCh)
	}
	cc.writeMu.Unlock()
}

func (cc *clientConsole) writeLoop() {
	for data := range cc.writeCh {
		if len(data) == 0 {
			continue
		}
		if cc.stream == nil {
			cc.close()
			return
		}
		if _, err := cc.stream.Write(data); err != nil {
			cc.close()
			return
		}
	}
	if cw, ok := cc.stream.(closeWriterStream); ok {
		_ = cw.CloseWrite()
	}
}

func (cc *clientConsole) resize(rows, cols uint16) {
	if rows == 0 || cols == 0 || cc.stream == nil {
		return
	}
	if resizer, ok := cc.stream.(resizableConsoleStream); ok {
		_ = resizer.Resize(rows, cols)
	}
}

func (cc *clientConsole) close() {
	cc.closeOnce.Do(func() {
		close(cc.closedCh)
		cc.markRemoteEOF()
		if cc.stream != nil {
			_ = cc.stream.Close()
		}
	})
}

func (c *Client) closeAllConsoles() {
	c.consoleMu.Lock()
	defer c.consoleMu.Unlock()
	for id, cc := range c.consoles {
		cc.close()
		delete(c.consoles, id)
	}
}

func (c *Client) removeConsole(sessionID string) *clientConsole {
	c.consoleMu.Lock()
	defer c.consoleMu.Unlock()
	cc := c.consoles[sessionID]
	delete(c.consoles, sessionID)
	return cc
}

func (c *Client) handleConsoleOpen(ctx context.Context, open api.WorkerConsoleOpen) {
	sessionID := strings.TrimSpace(open.SessionID)
	if sessionID == "" {
		return
	}
	sendClose := func(exitCode int, errMsg string) {
		_ = c.send(ctx, api.WorkerConsoleClose{
			WorkerMessage: api.WorkerMessage{
				Version:  ProtocolVersion,
				Type:     "worker.console.close",
				ID:       uuid.NewString(),
				WorkerID: c.WorkerID(),
			},
			SessionID: sessionID,
			ExitCode:  exitCode,
			Error:     errMsg,
		})
	}

	vmID := strings.TrimSpace(open.VMID)
	if vmID == "" {
		sendClose(1, "sandbox vm_id is required")
		return
	}

	// Intentionally NOT gated on c.Config.AllowsHostShell(): this attaches to
	// a tenant sandbox runtime console, not the worker host OS.
	svc := c.getSandboxService()
	if svc == nil {
		sendClose(1, fmt.Sprintf("%s: sandbox runtime service is not configured", cruntime.ErrUnsupported))
		return
	}
	mgr := c.getVMManager()
	if mgr == nil {
		sendClose(1, "vm manager is not configured")
		return
	}

	v, err := mgr.GetVM(ctx, vmID)
	if err != nil {
		sendClose(1, fmt.Sprintf("get sandbox %s: %v", vmID, err))
		return
	}
	if v == nil {
		sendClose(1, fmt.Sprintf("sandbox %s not found", vmID))
		return
	}
	if !v.Status.IsActiveRunning() {
		sendClose(1, fmt.Sprintf("sandbox %s is not running (status=%s)", vmID, v.Status))
		return
	}

	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		sendClose(1, err.Error())
		return
	}

	inst := c.buildDriverSandboxInstance(v, kind, mgr)
	if kind == cruntime.KindFirecracker && inst.Handle.VsockPath == "" {
		if vsockPath := mgr.GetVMVsockPath(v); vsockPath != "" {
			inst.Handle.VsockPath = vsockPath
		}
	}

	rows := open.Rows
	cols := open.Cols
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}

	stream, err := svc.OpenConsole(ctx, inst, cruntime.ConsoleOpts{
		Rows:        rows,
		Cols:        cols,
		AttachStdin: open.AttachStdin,
	})
	if err != nil {
		sendClose(1, err.Error())
		return
	}

	cc := newClientConsole(sessionID, stream)
	c.consoleMu.Lock()
	if c.consoles == nil {
		c.consoles = make(map[string]*clientConsole)
	}
	c.consoles[sessionID] = cc
	c.consoleMu.Unlock()

	if ctx.Err() != nil {
		c.removeConsole(sessionID)
		cc.close()
		return
	}

	// Signal readiness with an empty data frame (matches tunnel and shell protocols).
	if err := c.send(ctx, api.WorkerConsoleData{
		WorkerMessage: api.WorkerMessage{
			Version:  ProtocolVersion,
			Type:     "worker.console.data",
			ID:       uuid.NewString(),
			WorkerID: c.WorkerID(),
		},
		SessionID: sessionID,
	}); err != nil {
		c.removeConsole(sessionID)
		cc.close()
		return
	}

	// Pump console output -> base64 worker.console.data frames until EOF/error.
	go func() {
		defer func() {
			c.removeConsole(sessionID)
			cc.close()
		}()
		buf := make([]byte, 32*1024)
		var readErr error
		for {
			n, rErr := stream.Read(buf)
			if n > 0 {
				frame := api.WorkerConsoleData{
					WorkerMessage: api.WorkerMessage{
						Version:  ProtocolVersion,
						Type:     "worker.console.data",
						ID:       uuid.NewString(),
						WorkerID: c.WorkerID(),
					},
					SessionID: sessionID,
					Data:      base64.StdEncoding.EncodeToString(buf[:n]),
				}
				if sendErr := c.send(ctx, frame); sendErr != nil {
					return
				}
			}
			if rErr != nil {
				readErr = rErr
				break
			}
		}

		if readErr == nil || errors.Is(readErr, io.EOF) || errors.Is(readErr, net.ErrClosed) || errors.Is(readErr, io.ErrClosedPipe) {
			sendClose(0, "")
			return
		}
		sendClose(1, readErr.Error())
	}()
}

func (c *Client) handleConsoleData(frame api.WorkerConsoleData) {
	if frame.SessionID == "" {
		return
	}
	c.consoleMu.Lock()
	cc := c.consoles[frame.SessionID]
	c.consoleMu.Unlock()
	if cc == nil {
		return
	}
	if frame.Data != "" {
		if data, err := base64.StdEncoding.DecodeString(frame.Data); err == nil && len(data) > 0 {
			cc.enqueueWrite(data)
		}
	}
	if frame.EOF {
		cc.markRemoteEOF()
	}
}

func (c *Client) handleConsoleResize(frame api.WorkerConsoleResize) {
	if frame.SessionID == "" {
		return
	}
	c.consoleMu.Lock()
	cc := c.consoles[frame.SessionID]
	c.consoleMu.Unlock()
	if cc == nil {
		return
	}
	cc.resize(frame.Rows, frame.Cols)
}

func (c *Client) handleConsoleClose(frame api.WorkerConsoleClose) {
	if frame.SessionID == "" {
		return
	}
	if cc := c.removeConsole(frame.SessionID); cc != nil {
		cc.close()
	}
}
