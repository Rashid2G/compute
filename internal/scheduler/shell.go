package scheduler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
)

// WorkerShellOptions configures an interactive host shell session or
// non-interactive command execution on a worker.
type WorkerShellOptions struct {
	Shell   string
	Command string
	Rows    uint16
	Cols    uint16
	Env     map[string]string
}

type workerShell struct {
	id        string
	workerID  string
	relayConn net.Conn

	readyOnce sync.Once
	readyCh   chan error

	writeMu   sync.Mutex
	writeCh   chan []byte
	writeDone bool

	exitCode atomic.Int32

	closeOnce sync.Once
	closedCh  chan struct{}
}

func newWorkerShell(id, workerID string, relayConn net.Conn) *workerShell {
	ws := &workerShell{
		id:        id,
		workerID:  workerID,
		relayConn: relayConn,
		readyCh:   make(chan error, 1),
		writeCh:   make(chan []byte, 128),
		closedCh:  make(chan struct{}),
	}
	go ws.writeLoop()
	return ws
}

func (ws *workerShell) signalReady(err error) {
	ws.readyOnce.Do(func() {
		ws.readyCh <- err
	})
}

func (ws *workerShell) enqueueWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	ws.writeMu.Lock()
	if ws.writeDone {
		ws.writeMu.Unlock()
		return
	}
	ch := ws.writeCh
	ws.writeMu.Unlock()

	select {
	case ch <- data:
	case <-ws.closedCh:
	}
}

func (ws *workerShell) markRemoteEOF() {
	ws.writeMu.Lock()
	if !ws.writeDone {
		ws.writeDone = true
		close(ws.writeCh)
	}
	ws.writeMu.Unlock()
}

func (ws *workerShell) writeLoop() {
	for data := range ws.writeCh {
		if len(data) == 0 {
			continue
		}
		if _, err := ws.relayConn.Write(data); err != nil {
			ws.close()
			return
		}
	}
	ws.close()
}

func (ws *workerShell) close() {
	ws.closeOnce.Do(func() {
		close(ws.closedCh)
		ws.markRemoteEOF()
		_ = ws.relayConn.Close()
		ws.signalReady(errors.New("shell closed"))
	})
}

// WorkerShellSession is an active interactive PTY stream to a connected worker host.
type WorkerShellSession struct {
	registry  *WorkerRegistry
	workerID  string
	sessionID string
	conn      net.Conn
	ws        *workerShell
	closeOnce sync.Once
}

func (s *WorkerShellSession) Read(p []byte) (int, error)  { return s.conn.Read(p) }
func (s *WorkerShellSession) Write(p []byte) (int, error) { return s.conn.Write(p) }

// Resize sends a terminal window resize event to the remote worker PTY.
func (s *WorkerShellSession) Resize(rows, cols uint16) error {
	if rows == 0 || cols == 0 {
		return nil
	}
	return s.registry.Send(context.Background(), s.workerID, api.WorkerShellResize{
		WorkerMessage: api.WorkerMessage{
			Version:  2,
			Type:     "worker.shell.resize",
			ID:       uuid.NewString(),
			WorkerID: s.workerID,
		},
		SessionID: s.sessionID,
		Rows:      rows,
		Cols:      cols,
	})
}

// ExitCode returns the shell process exit code reported by the worker (0 if still running or clean exit).
func (s *WorkerShellSession) ExitCode() int {
	if s.ws == nil {
		return 0
	}
	return int(s.ws.exitCode.Load())
}

// Close closes the local side of the shell session and signals the remote worker.
func (s *WorkerShellSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.conn.Close()
		_ = s.registry.Send(context.Background(), s.workerID, api.WorkerShellClose{
			WorkerMessage: api.WorkerMessage{
				Version:  2,
				Type:     "worker.shell.close",
				ID:       uuid.NewString(),
				WorkerID: s.workerID,
			},
			SessionID: s.sessionID,
		})
	})
	return err
}

// OpenShell opens an interactive PTY shell session on the target worker host.
func (r *WorkerRegistry) OpenShell(ctx context.Context, workerID string, opts WorkerShellOptions) (*WorkerShellSession, error) {
	w, ok := r.Get(workerID)
	if !ok || w == nil {
		return nil, fmt.Errorf("worker %s is not connected", workerID)
	}
	if w.closedFlag.Load() {
		return nil, fmt.Errorf("worker %s connection is closed", workerID)
	}

	sessionID := "sh_" + uuid.NewString()
	callerConn, relayConn := net.Pipe()
	ws := newWorkerShell(sessionID, workerID, relayConn)

	w.shellMu.Lock()
	if w.shells == nil {
		w.shells = make(map[string]*workerShell)
	}
	w.shells[sessionID] = ws
	w.shellMu.Unlock()

	removeShell := func() {
		w.shellMu.Lock()
		delete(w.shells, sessionID)
		w.shellMu.Unlock()
	}

	openMsg := api.WorkerShellOpen{
		WorkerMessage: api.WorkerMessage{
			Version:  2,
			Type:     "worker.shell.open",
			ID:       uuid.NewString(),
			WorkerID: workerID,
		},
		SessionID: sessionID,
		Shell:     opts.Shell,
		Command:   opts.Command,
		Rows:      opts.Rows,
		Cols:      opts.Cols,
		Env:       opts.Env,
	}
	if err := r.Send(ctx, workerID, openMsg); err != nil {
		removeShell()
		ws.close()
		_ = callerConn.Close()
		return nil, err
	}

	select {
	case err := <-ws.readyCh:
		if err != nil {
			removeShell()
			ws.close()
			_ = callerConn.Close()
			return nil, err
		}
	case <-ctx.Done():
		removeShell()
		ws.close()
		_ = callerConn.Close()
		_ = r.Send(context.Background(), workerID, api.WorkerShellClose{
			WorkerMessage: api.WorkerMessage{
				Version:  2,
				Type:     "worker.shell.close",
				ID:       uuid.NewString(),
				WorkerID: workerID,
			},
			SessionID: sessionID,
			Error:     ctx.Err().Error(),
		})
		return nil, ctx.Err()
	}

	// Pump callerConn -> relayConn -> worker WebSocket
	go func() {
		defer func() {
			removeShell()
			ws.close()
		}()
		buf := make([]byte, 32*1024)
		for {
			n, err := relayConn.Read(buf)
			if n > 0 {
				frame := api.WorkerShellData{
					WorkerMessage: api.WorkerMessage{
						Version:  2,
						Type:     "worker.shell.data",
						ID:       uuid.NewString(),
						WorkerID: workerID,
					},
					SessionID: sessionID,
					Data:      base64.StdEncoding.EncodeToString(buf[:n]),
				}
				if sendErr := r.Send(context.Background(), workerID, frame); sendErr != nil {
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = r.Send(context.Background(), workerID, api.WorkerShellData{
						WorkerMessage: api.WorkerMessage{
							Version:  2,
							Type:     "worker.shell.data",
							ID:       uuid.NewString(),
							WorkerID: workerID,
						},
						SessionID: sessionID,
						EOF:       true,
					})
				} else {
					_ = r.Send(context.Background(), workerID, api.WorkerShellClose{
						WorkerMessage: api.WorkerMessage{
							Version:  2,
							Type:     "worker.shell.close",
							ID:       uuid.NewString(),
							WorkerID: workerID,
						},
						SessionID: sessionID,
						Error:     err.Error(),
					})
				}
				return
			}
		}
	}()

	return &WorkerShellSession{
		registry:  r,
		workerID:  workerID,
		sessionID: sessionID,
		conn:      callerConn,
		ws:        ws,
	}, nil
}

// HandleShellFrame processes worker.shell.data and worker.shell.close frames from a worker.
func (r *WorkerRegistry) HandleShellFrame(workerID string, msgType string, raw json.RawMessage) {
	findShell := func(sessionID string) (*Worker, *workerShell) {
		if workerID != "" {
			if w, ok := r.Get(workerID); ok {
				w.shellMu.Lock()
				ws := w.shells[sessionID]
				w.shellMu.Unlock()
				if ws != nil {
					return w, ws
				}
			}
		}
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, w := range r.workers {
			w.shellMu.Lock()
			ws := w.shells[sessionID]
			w.shellMu.Unlock()
			if ws != nil {
				return w, ws
			}
		}
		return nil, nil
	}

	switch msgType {
	case "worker.shell.data":
		var frame api.WorkerShellData
		if err := json.Unmarshal(raw, &frame); err != nil || frame.SessionID == "" {
			return
		}
		_, ws := findShell(frame.SessionID)
		if ws == nil {
			return
		}
		ws.signalReady(nil)
		if frame.Data != "" {
			data, err := base64.StdEncoding.DecodeString(frame.Data)
			if err == nil && len(data) > 0 {
				ws.enqueueWrite(data)
			}
		}
		if frame.EOF {
			ws.markRemoteEOF()
		}

	case "worker.shell.close":
		var frame api.WorkerShellClose
		if err := json.Unmarshal(raw, &frame); err != nil || frame.SessionID == "" {
			return
		}
		w, ws := findShell(frame.SessionID)
		if ws == nil {
			return
		}
		ws.exitCode.Store(int32(frame.ExitCode))
		if w != nil {
			w.shellMu.Lock()
			delete(w.shells, frame.SessionID)
			w.shellMu.Unlock()
		}
		errMsg := frame.Error
		if errMsg == "" {
			errMsg = "shell closed"
		}
		ws.signalReady(errors.New(errMsg))
		// Close only writeCh so writeLoop drains all previously queued
		// worker.shell.data frames into relayConn before calling ws.close().
		// exitCode is already stored above, so callers observe the final
		// exit code once relayConn reaches EOF.
		ws.markRemoteEOF()
	}
}
