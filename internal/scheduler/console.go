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

// WorkerConsoleOptions configures an interactive console session for a sandbox
// running on a remote worker.
type WorkerConsoleOptions struct {
	VMID        string
	Rows        uint16
	Cols        uint16
	Term        string
	AttachStdin bool
}

type workerConsole struct {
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

func newWorkerConsole(id, workerID string, relayConn net.Conn) *workerConsole {
	wc := &workerConsole{
		id:        id,
		workerID:  workerID,
		relayConn: relayConn,
		readyCh:   make(chan error, 1),
		writeCh:   make(chan []byte, 128),
		closedCh:  make(chan struct{}),
	}
	go wc.writeLoop()
	return wc
}

func (wc *workerConsole) signalReady(err error) {
	wc.readyOnce.Do(func() {
		wc.readyCh <- err
	})
}

func (wc *workerConsole) enqueueWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	wc.writeMu.Lock()
	if wc.writeDone {
		wc.writeMu.Unlock()
		return
	}
	ch := wc.writeCh
	wc.writeMu.Unlock()

	select {
	case ch <- data:
	case <-wc.closedCh:
	}
}

func (wc *workerConsole) markRemoteEOF() {
	wc.writeMu.Lock()
	if !wc.writeDone {
		wc.writeDone = true
		close(wc.writeCh)
	}
	wc.writeMu.Unlock()
}

func (wc *workerConsole) writeLoop() {
	for data := range wc.writeCh {
		if len(data) == 0 {
			continue
		}
		if _, err := wc.relayConn.Write(data); err != nil {
			wc.close()
			return
		}
	}
	wc.close()
}

func (wc *workerConsole) close() {
	wc.closeOnce.Do(func() {
		close(wc.closedCh)
		wc.markRemoteEOF()
		_ = wc.relayConn.Close()
		wc.signalReady(errors.New("console closed"))
	})
}

// WorkerConsoleSession is an active interactive console stream to a sandbox on
// a connected worker.
type WorkerConsoleSession struct {
	registry  *WorkerRegistry
	workerID  string
	sessionID string
	conn      net.Conn
	wc        *workerConsole
	closeOnce sync.Once
}

func (s *WorkerConsoleSession) Read(p []byte) (int, error)  { return s.conn.Read(p) }
func (s *WorkerConsoleSession) Write(p []byte) (int, error) { return s.conn.Write(p) }

// Resize sends a terminal window resize event to the remote sandbox console.
func (s *WorkerConsoleSession) Resize(rows, cols uint16) error {
	if rows == 0 || cols == 0 {
		return nil
	}
	return s.registry.Send(context.Background(), s.workerID, api.WorkerConsoleResize{
		WorkerMessage: api.WorkerMessage{
			Version:  2,
			Type:     "worker.console.resize",
			ID:       uuid.NewString(),
			WorkerID: s.workerID,
		},
		SessionID: s.sessionID,
		Rows:      rows,
		Cols:      cols,
	})
}

// ExitCode returns the console exit code reported by the worker (0 if still running or clean exit).
func (s *WorkerConsoleSession) ExitCode() int {
	if s.wc == nil {
		return 0
	}
	return int(s.wc.exitCode.Load())
}

// Close closes the local side of the console session and signals the remote worker.
func (s *WorkerConsoleSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.conn.Close()
		_ = s.registry.Send(context.Background(), s.workerID, api.WorkerConsoleClose{
			WorkerMessage: api.WorkerMessage{
				Version:  2,
				Type:     "worker.console.close",
				ID:       uuid.NewString(),
				WorkerID: s.workerID,
			},
			SessionID: s.sessionID,
		})
	})
	return err
}

// OpenConsole opens an interactive console session for a sandbox on the target worker.
func (r *WorkerRegistry) OpenConsole(ctx context.Context, workerID string, opts WorkerConsoleOptions) (*WorkerConsoleSession, error) {
	if opts.VMID == "" {
		return nil, errors.New("sandbox vm_id is required")
	}
	w, ok := r.Get(workerID)
	if !ok || w == nil {
		return nil, fmt.Errorf("worker %s is not connected", workerID)
	}
	if w.closedFlag.Load() {
		return nil, fmt.Errorf("worker %s connection is closed", workerID)
	}

	sessionID := "con_" + uuid.NewString()
	callerConn, relayConn := net.Pipe()
	wc := newWorkerConsole(sessionID, workerID, relayConn)

	w.consoleMu.Lock()
	w.rpcMu.Lock()
	closed := w.closed
	w.rpcMu.Unlock()
	if closed {
		w.consoleMu.Unlock()
		wc.close()
		_ = callerConn.Close()
		return nil, fmt.Errorf("worker %s connection is closed", workerID)
	}
	if w.consoles == nil {
		w.consoles = make(map[string]*workerConsole)
	}
	w.consoles[sessionID] = wc
	w.consoleMu.Unlock()

	removeConsole := func() {
		w.consoleMu.Lock()
		delete(w.consoles, sessionID)
		w.consoleMu.Unlock()
	}

	openMsg := api.WorkerConsoleOpen{
		WorkerMessage: api.WorkerMessage{
			Version:  2,
			Type:     "worker.console.open",
			ID:       uuid.NewString(),
			WorkerID: workerID,
		},
		SessionID:   sessionID,
		VMID:        opts.VMID,
		Rows:        opts.Rows,
		Cols:        opts.Cols,
		Term:        opts.Term,
		AttachStdin: opts.AttachStdin,
	}
	if err := r.Send(ctx, workerID, openMsg); err != nil {
		removeConsole()
		wc.close()
		_ = callerConn.Close()
		return nil, err
	}

	select {
	case err := <-wc.readyCh:
		if err != nil {
			removeConsole()
			wc.close()
			_ = callerConn.Close()
			return nil, err
		}
	case <-ctx.Done():
		removeConsole()
		wc.close()
		_ = callerConn.Close()
		_ = r.Send(context.Background(), workerID, api.WorkerConsoleClose{
			WorkerMessage: api.WorkerMessage{
				Version:  2,
				Type:     "worker.console.close",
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
			removeConsole()
			wc.close()
		}()
		buf := make([]byte, 32*1024)
		for {
			n, err := relayConn.Read(buf)
			if n > 0 {
				frame := api.WorkerConsoleData{
					WorkerMessage: api.WorkerMessage{
						Version:  2,
						Type:     "worker.console.data",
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
					_ = r.Send(context.Background(), workerID, api.WorkerConsoleData{
						WorkerMessage: api.WorkerMessage{
							Version:  2,
							Type:     "worker.console.data",
							ID:       uuid.NewString(),
							WorkerID: workerID,
						},
						SessionID: sessionID,
						EOF:       true,
					})
				} else {
					_ = r.Send(context.Background(), workerID, api.WorkerConsoleClose{
						WorkerMessage: api.WorkerMessage{
							Version:  2,
							Type:     "worker.console.close",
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

	return &WorkerConsoleSession{
		registry:  r,
		workerID:  workerID,
		sessionID: sessionID,
		conn:      callerConn,
		wc:        wc,
	}, nil
}

// HandleConsoleFrame processes worker.console.data and worker.console.close frames from a worker.
func (r *WorkerRegistry) HandleConsoleFrame(workerID string, msgType string, raw json.RawMessage) {
	findConsole := func(sessionID string) (*Worker, *workerConsole) {
		if workerID != "" {
			if w, ok := r.Get(workerID); ok {
				w.consoleMu.Lock()
				wc := w.consoles[sessionID]
				w.consoleMu.Unlock()
				if wc != nil {
					return w, wc
				}
			}
		}
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, w := range r.workers {
			w.consoleMu.Lock()
			wc := w.consoles[sessionID]
			w.consoleMu.Unlock()
			if wc != nil {
				return w, wc
			}
		}
		return nil, nil
	}

	switch msgType {
	case "worker.console.data":
		var frame api.WorkerConsoleData
		if err := json.Unmarshal(raw, &frame); err != nil || frame.SessionID == "" {
			return
		}
		_, wc := findConsole(frame.SessionID)
		if wc == nil {
			return
		}
		wc.signalReady(nil)
		if frame.Data != "" {
			data, err := base64.StdEncoding.DecodeString(frame.Data)
			if err == nil && len(data) > 0 {
				wc.enqueueWrite(data)
			}
		}
		if frame.EOF {
			wc.markRemoteEOF()
		}

	case "worker.console.close":
		var frame api.WorkerConsoleClose
		if err := json.Unmarshal(raw, &frame); err != nil || frame.SessionID == "" {
			return
		}
		w, wc := findConsole(frame.SessionID)
		if wc == nil {
			return
		}
		wc.exitCode.Store(int32(frame.ExitCode))
		if w != nil {
			w.consoleMu.Lock()
			delete(w.consoles, frame.SessionID)
			w.consoleMu.Unlock()
		}
		errMsg := frame.Error
		if errMsg == "" {
			errMsg = "console closed"
		}
		wc.signalReady(errors.New(errMsg))
		// Close only writeCh so writeLoop drains all previously queued
		// worker.console.data frames into relayConn before calling wc.close().
		wc.markRemoteEOF()
	}
}
