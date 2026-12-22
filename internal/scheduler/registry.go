// Package scheduler contains the daemon's worker stream registry and scheduling primitives.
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
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

type rpcResult struct {
	resp api.WorkerRPCResponse
	err  error
}

type workerTunnel struct {
	id        string
	workerID  string
	relayConn net.Conn

	readyOnce sync.Once
	readyCh   chan error

	writeMu   sync.Mutex
	writeCh   chan []byte
	writeDone bool

	closeOnce sync.Once
	closedCh  chan struct{}
}

func newWorkerTunnel(id, workerID string, relayConn net.Conn) *workerTunnel {
	wt := &workerTunnel{
		id:        id,
		workerID:  workerID,
		relayConn: relayConn,
		readyCh:   make(chan error, 1),
		writeCh:   make(chan []byte, 128),
		closedCh:  make(chan struct{}),
	}
	go wt.writeLoop()
	return wt
}

func (wt *workerTunnel) signalReady(err error) {
	wt.readyOnce.Do(func() {
		wt.readyCh <- err
	})
}

func (wt *workerTunnel) enqueueWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	wt.writeMu.Lock()
	if wt.writeDone {
		wt.writeMu.Unlock()
		return
	}
	ch := wt.writeCh
	wt.writeMu.Unlock()

	select {
	case ch <- data:
	case <-wt.closedCh:
	}
}

func (wt *workerTunnel) markRemoteEOF() {
	wt.writeMu.Lock()
	if !wt.writeDone {
		wt.writeDone = true
		close(wt.writeCh)
	}
	wt.writeMu.Unlock()
}

func (wt *workerTunnel) writeLoop() {
	for data := range wt.writeCh {
		if len(data) == 0 {
			continue
		}
		if _, err := wt.relayConn.Write(data); err != nil {
			wt.close()
			return
		}
	}
	// Remote sent EOF and all buffered writes have flushed to relayConn.
	// Close relayConn so callerConn.Read receives io.EOF.
	wt.close()
}

func (wt *workerTunnel) close() {
	wt.closeOnce.Do(func() {
		close(wt.closedCh)
		wt.markRemoteEOF()
		_ = wt.relayConn.Close()
		wt.signalReady(errors.New("tunnel closed"))
	})
}

// Worker is an authenticated, live worker stream.
type Worker struct {
	ID               string
	PoolID           string
	OrganizationID   string
	stateMu          sync.RWMutex
	Labels           map[string]string
	Capabilities     map[string]interface{}
	Metrics          map[string]interface{}
	Status           string
	ConnectedAt      time.Time
	conn             *websocket.Conn
	writeMu          sync.Mutex
	statusOpMu       sync.Mutex
	heartbeatSeen    atomic.Bool
	lastSeenUnixNano atomic.Int64

	rpcMu      sync.Mutex
	closed     bool
	closedFlag atomic.Bool
	streamCtx  context.Context
	pendingRPC map[string]chan rpcResult

	tunMu   sync.Mutex
	tunnels map[string]*workerTunnel

	shellMu sync.Mutex
	shells  map[string]*workerShell

	consoleMu sync.Mutex
	consoles  map[string]*workerConsole
}

// SnapshotState returns a concurrency-safe snapshot of the worker's mutable state.
func (w *Worker) SnapshotState() (poolID, status string, labels map[string]string, caps map[string]interface{}, metrics map[string]interface{}) {
	w.stateMu.RLock()
	defer w.stateMu.RUnlock()
	return w.PoolID, w.Status, w.Labels, w.Capabilities, w.Metrics
}

// UpdateHeartbeatState updates the worker's capabilities, metrics, and optional status under stateMu.
func (w *Worker) UpdateHeartbeatState(caps, metrics map[string]interface{}, status string) {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	w.Capabilities = caps
	w.Metrics = metrics
	if status != "" {
		w.Status = status
	}
}

// SetPoolID updates the worker's pool ID under stateMu.
func (w *Worker) SetPoolID(poolID string) {
	w.stateMu.Lock()
	w.PoolID = poolID
	w.stateMu.Unlock()
}

// SetLabels updates the worker's label map under stateMu.
func (w *Worker) SetLabels(labels map[string]string) {
	w.stateMu.Lock()
	w.Labels = labels
	w.stateMu.Unlock()
}

// SetStatus updates the worker's status under stateMu.
func (w *Worker) SetStatus(status string) {
	w.stateMu.Lock()
	w.Status = status
	w.stateMu.Unlock()
}

// Touch records inbound activity on the worker stream for liveness tracking.
func (w *Worker) Touch() {
	if w == nil {
		return
	}
	w.lastSeenUnixNano.Store(time.Now().UTC().UnixNano())
}

// LastSeen returns the timestamp of the last inbound frame (or connection time if none yet).
func (w *Worker) LastSeen() time.Time {
	if w == nil {
		return time.Time{}
	}
	ns := w.lastSeenUnixNano.Load()
	if ns <= 0 {
		return w.ConnectedAt
	}
	return time.Unix(0, ns).UTC()
}

// WithStatusLock serializes worker status transitions against concurrent heartbeats and disconnects.
func (w *Worker) WithStatusLock(fn func()) {
	if w == nil || fn == nil {
		return
	}
	w.statusOpMu.Lock()
	defer w.statusOpMu.Unlock()
	fn()
}

func (w *Worker) closeAll(err error) {
	w.closedFlag.Store(true)
	w.rpcMu.Lock()
	w.closed = true
	for reqID, ch := range w.pendingRPC {
		select {
		case ch <- rpcResult{err: err}:
		default:
		}
		delete(w.pendingRPC, reqID)
	}
	w.rpcMu.Unlock()

	w.tunMu.Lock()
	for tid, wt := range w.tunnels {
		wt.close()
		delete(w.tunnels, tid)
	}
	w.tunMu.Unlock()

	w.shellMu.Lock()
	for sid, ws := range w.shells {
		ws.close()
		delete(w.shells, sid)
	}
	w.shellMu.Unlock()

	w.consoleMu.Lock()
	for cid, wc := range w.consoles {
		wc.close()
		delete(w.consoles, cid)
	}
	w.consoleMu.Unlock()
}

// WorkerRegistry tracks connected workers. Persistence remains the repository's responsibility.
type WorkerRegistry struct {
	mu      sync.RWMutex
	workers map[string]*Worker
}

func NewWorkerRegistry() *WorkerRegistry { return &WorkerRegistry{workers: make(map[string]*Worker)} }

func (r *WorkerRegistry) Register(w *Worker) error {
	if w == nil || w.ID == "" || w.conn == nil {
		return errors.New("worker id and connection are required")
	}
	w.ConnectedAt = time.Now().UTC()
	w.lastSeenUnixNano.Store(w.ConnectedAt.UnixNano())
	w.rpcMu.Lock()
	if w.pendingRPC == nil {
		w.pendingRPC = make(map[string]chan rpcResult)
	}
	w.closed = false
	w.closedFlag.Store(false)
	w.rpcMu.Unlock()

	w.tunMu.Lock()
	if w.tunnels == nil {
		w.tunnels = make(map[string]*workerTunnel)
	}
	w.tunMu.Unlock()

	w.shellMu.Lock()
	if w.shells == nil {
		w.shells = make(map[string]*workerShell)
	}
	w.shellMu.Unlock()

	w.consoleMu.Lock()
	if w.consoles == nil {
		w.consoles = make(map[string]*workerConsole)
	}
	w.consoleMu.Unlock()

	r.mu.Lock()
	prev := r.workers[w.ID]
	r.workers[w.ID] = w
	r.mu.Unlock()

	if prev != nil && prev != w {
		prev.closeAll(errors.New("worker reconnected"))
	}
	return nil
}

func (r *WorkerRegistry) Remove(id string, conn *websocket.Conn) {
	r.mu.Lock()
	var removed *Worker
	if w := r.workers[id]; w != nil && w.conn == conn {
		removed = w
		delete(r.workers, id)
	}
	r.mu.Unlock()
	if removed != nil {
		removed.closeAll(errors.New("worker disconnected"))
	}
}

// Disconnect forcibly closes the active WebSocket connection for worker id and removes it from the registry.
func (r *WorkerRegistry) Disconnect(id, reason string) bool {
	r.mu.Lock()
	removed := r.workers[id]
	if removed != nil {
		delete(r.workers, id)
	}
	r.mu.Unlock()
	if removed == nil {
		return false
	}
	if reason == "" {
		reason = "worker revoked"
	}
	removed.closeAll(errors.New(reason))
	if removed.conn != nil {
		_ = removed.conn.Close(websocket.StatusPolicyViolation, reason)
	}
	return true
}

// ReapStale removes and closes connected workers whose last inbound frame is older than timeout.
// It re-checks worker identity under the write lock so a concurrent reconnect is never disrupted.
func (r *WorkerRegistry) ReapStale(timeout time.Duration) []*Worker {
	if timeout <= 0 {
		return nil
	}
	now := time.Now().UTC()
	r.mu.RLock()
	var candidates []*Worker
	for _, w := range r.workers {
		if w == nil {
			continue
		}
		last := w.LastSeen()
		if !last.IsZero() && now.Sub(last) > timeout {
			candidates = append(candidates, w)
		}
	}
	r.mu.RUnlock()
	if len(candidates) == 0 {
		return nil
	}

	var reaped []*Worker
	r.mu.Lock()
	for _, cand := range candidates {
		cur := r.workers[cand.ID]
		if cur != cand {
			continue
		}
		// Re-check under lock in case a frame arrived between RLock and Lock.
		last := cand.LastSeen()
		if !last.IsZero() && time.Since(last) <= timeout {
			continue
		}
		delete(r.workers, cand.ID)
		reaped = append(reaped, cand)
	}
	r.mu.Unlock()

	for _, w := range reaped {
		w.closeAll(errors.New("worker heartbeat timeout"))
		if w.conn != nil {
			_ = w.conn.Close(websocket.StatusPolicyViolation, "worker heartbeat timeout")
		}
	}
	return reaped
}

func (r *WorkerRegistry) Get(id string) (*Worker, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	w, ok := r.workers[id]
	return w, ok
}

func (r *WorkerRegistry) List() []*Worker {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Worker, 0, len(r.workers))
	for _, w := range r.workers {
		out = append(out, w)
	}
	return out
}

// Send marshals a protocol message and writes it on the worker's active stream.
func (r *WorkerRegistry) Send(ctx context.Context, workerID string, message any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w, ok := r.Get(workerID)
	if !ok {
		return errors.New("worker is not connected")
	}
	if w.closedFlag.Load() {
		return errors.New("worker stream closed")
	}
	b, err := json.Marshal(message)
	if err != nil {
		return err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.closedFlag.Load() {
		return errors.New("worker stream closed")
	}
	baseCtx := w.streamCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	defer cancel()
	return w.conn.Write(writeCtx, websocket.MessageText, b)
}

// CallRPC sends an RPC request to a connected worker and waits for its response or context cancellation.
func (r *WorkerRegistry) CallRPC(ctx context.Context, workerID, method string, reqPayload any, respOut any) error {
	w, ok := r.Get(workerID)
	if !ok {
		return fmt.Errorf("worker %s is not connected", workerID)
	}

	var rawPayload json.RawMessage
	if reqPayload != nil {
		switch v := reqPayload.(type) {
		case json.RawMessage:
			rawPayload = v
		case []byte:
			rawPayload = json.RawMessage(v)
		default:
			b, err := json.Marshal(reqPayload)
			if err != nil {
				return fmt.Errorf("marshal rpc payload: %w", err)
			}
			rawPayload = b
		}
	}

	reqID := uuid.NewString()
	ch := make(chan rpcResult, 1)

	w.rpcMu.Lock()
	if w.closed {
		w.rpcMu.Unlock()
		return fmt.Errorf("worker %s disconnected", workerID)
	}
	if w.pendingRPC == nil {
		w.pendingRPC = make(map[string]chan rpcResult)
	}
	w.pendingRPC[reqID] = ch
	w.rpcMu.Unlock()

	defer func() {
		w.rpcMu.Lock()
		delete(w.pendingRPC, reqID)
		w.rpcMu.Unlock()
	}()

	req := api.WorkerRPCRequest{
		WorkerMessage: api.WorkerMessage{
			Version:  1,
			Type:     "worker.rpc.req",
			ID:       reqID,
			WorkerID: workerID,
		},
		RequestID: reqID,
		Method:    method,
		Payload:   rawPayload,
	}

	if err := r.Send(ctx, workerID, req); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if res.resp.Error != "" {
			if res.resp.Code == api.ErrCodeResourceLimitExceeded && len(res.resp.Result) > 0 {
				var rle api.ResourceLimitError
				if err := json.Unmarshal(res.resp.Result, &rle); err == nil && rle.Code != "" {
					return &rle
				}
			}
			return errors.New(res.resp.Error)
		}
		if respOut != nil && len(res.resp.Result) > 0 {
			if err := json.Unmarshal(res.resp.Result, respOut); err != nil {
				return fmt.Errorf("decode rpc response for %s: %w", method, err)
			}
		}
		return nil
	}
}

// HandleRPCResponse delivers a worker.rpc.resp frame to its awaiting CallRPC caller.
func (r *WorkerRegistry) HandleRPCResponse(resp api.WorkerRPCResponse) {
	if resp.RequestID == "" {
		return
	}
	var target *Worker
	if resp.WorkerID != "" {
		target, _ = r.Get(resp.WorkerID)
	}
	if target == nil {
		r.mu.RLock()
		for _, w := range r.workers {
			w.rpcMu.Lock()
			_, exists := w.pendingRPC[resp.RequestID]
			w.rpcMu.Unlock()
			if exists {
				target = w
				break
			}
		}
		r.mu.RUnlock()
	}
	if target == nil {
		return
	}

	target.rpcMu.Lock()
	ch, ok := target.pendingRPC[resp.RequestID]
	if ok {
		delete(target.pendingRPC, resp.RequestID)
	}
	target.rpcMu.Unlock()

	if ok && ch != nil {
		select {
		case ch <- rpcResult{resp: resp}:
		default:
		}
	}
}

// OpenTunnel opens a full-duplex TCP tunnel to targetAddr through a connected worker's WebSocket stream.
func (r *WorkerRegistry) OpenTunnel(ctx context.Context, workerID, targetAddr string) (net.Conn, error) {
	w, ok := r.Get(workerID)
	if !ok {
		return nil, fmt.Errorf("worker %s is not connected", workerID)
	}

	callerConn, relayConn := net.Pipe()
	tunnelID := "tun_" + uuid.NewString()
	wt := newWorkerTunnel(tunnelID, workerID, relayConn)

	w.tunMu.Lock()
	w.rpcMu.Lock()
	closed := w.closed
	w.rpcMu.Unlock()
	if closed {
		w.tunMu.Unlock()
		wt.close()
		_ = callerConn.Close()
		return nil, fmt.Errorf("worker %s disconnected", workerID)
	}
	if w.tunnels == nil {
		w.tunnels = make(map[string]*workerTunnel)
	}
	w.tunnels[tunnelID] = wt
	w.tunMu.Unlock()

	removeTunnel := func() {
		w.tunMu.Lock()
		delete(w.tunnels, tunnelID)
		w.tunMu.Unlock()
	}

	dialTimeoutMS := 10000
	if dl, ok := ctx.Deadline(); ok {
		if rem := int(time.Until(dl).Milliseconds()); rem > 0 {
			if rem < 100 {
				rem = 100
			} else if rem > 30000 {
				rem = 30000
			}
			dialTimeoutMS = rem
		}
	}

	openMsg := api.WorkerTunnelOpen{
		WorkerMessage: api.WorkerMessage{
			Version:  1,
			Type:     "worker.tunnel.open",
			ID:       tunnelID,
			WorkerID: workerID,
		},
		TunnelID:   tunnelID,
		TargetAddr: targetAddr,
		TimeoutMS:  dialTimeoutMS,
	}
	if err := r.Send(ctx, workerID, openMsg); err != nil {
		removeTunnel()
		wt.close()
		_ = callerConn.Close()
		return nil, err
	}

	select {
	case err := <-wt.readyCh:
		if err != nil {
			removeTunnel()
			wt.close()
			_ = callerConn.Close()
			return nil, err
		}
	case <-ctx.Done():
		removeTunnel()
		wt.close()
		_ = callerConn.Close()
		_ = r.Send(context.Background(), workerID, api.WorkerTunnelClose{
			WorkerMessage: api.WorkerMessage{
				Version:  1,
				Type:     "worker.tunnel.close",
				ID:       uuid.NewString(),
				WorkerID: workerID,
			},
			TunnelID: tunnelID,
			Error:    ctx.Err().Error(),
		})
		return nil, ctx.Err()
	}

	// Pump callerConn -> relayConn -> worker WebSocket
	go func() {
		defer func() {
			removeTunnel()
			wt.close()
		}()
		buf := make([]byte, 32*1024)
		for {
			n, err := relayConn.Read(buf)
			if n > 0 {
				frame := api.WorkerTunnelData{
					WorkerMessage: api.WorkerMessage{
						Version:  1,
						Type:     "worker.tunnel.data",
						ID:       uuid.NewString(),
						WorkerID: workerID,
					},
					TunnelID: tunnelID,
					Data:     base64.StdEncoding.EncodeToString(buf[:n]),
				}
				if sendErr := r.Send(context.Background(), workerID, frame); sendErr != nil {
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = r.Send(context.Background(), workerID, api.WorkerTunnelData{
						WorkerMessage: api.WorkerMessage{
							Version:  1,
							Type:     "worker.tunnel.data",
							ID:       uuid.NewString(),
							WorkerID: workerID,
						},
						TunnelID: tunnelID,
						EOF:      true,
					})
				} else {
					_ = r.Send(context.Background(), workerID, api.WorkerTunnelClose{
						WorkerMessage: api.WorkerMessage{
							Version:  1,
							Type:     "worker.tunnel.close",
							ID:       uuid.NewString(),
							WorkerID: workerID,
						},
						TunnelID: tunnelID,
						Error:    err.Error(),
					})
				}
				return
			}
		}
	}()

	return callerConn, nil
}

// HandleTunnelFrame processes worker.tunnel.data and worker.tunnel.close frames from a worker.
func (r *WorkerRegistry) HandleTunnelFrame(workerID string, msgType string, raw json.RawMessage) {
	var findTunnel = func(tunnelID string) (*Worker, *workerTunnel) {
		if workerID != "" {
			if w, ok := r.Get(workerID); ok {
				w.tunMu.Lock()
				wt := w.tunnels[tunnelID]
				w.tunMu.Unlock()
				if wt != nil {
					return w, wt
				}
			}
		}
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, w := range r.workers {
			w.tunMu.Lock()
			wt := w.tunnels[tunnelID]
			w.tunMu.Unlock()
			if wt != nil {
				return w, wt
			}
		}
		return nil, nil
	}

	switch msgType {
	case "worker.tunnel.data":
		var frame api.WorkerTunnelData
		if err := json.Unmarshal(raw, &frame); err != nil || frame.TunnelID == "" {
			return
		}
		_, wt := findTunnel(frame.TunnelID)
		if wt == nil {
			return
		}
		wt.signalReady(nil)
		if frame.Data != "" {
			data, err := base64.StdEncoding.DecodeString(frame.Data)
			if err == nil && len(data) > 0 {
				wt.enqueueWrite(data)
			}
		}
		if frame.EOF {
			wt.markRemoteEOF()
		}

	case "worker.tunnel.close":
		var frame api.WorkerTunnelClose
		if err := json.Unmarshal(raw, &frame); err != nil || frame.TunnelID == "" {
			return
		}
		w, wt := findTunnel(frame.TunnelID)
		if wt == nil {
			return
		}
		if w != nil {
			w.tunMu.Lock()
			delete(w.tunnels, frame.TunnelID)
			w.tunMu.Unlock()
		}
		errMsg := frame.Error
		if errMsg == "" {
			errMsg = "tunnel closed"
		}
		wt.signalReady(errors.New(errMsg))
		wt.close()
	}
}

// ServeStream processes worker messages after hello has authenticated and registered the connection.
func (r *WorkerRegistry) ServeStream(ctx context.Context, w *Worker, handle func(context.Context, *Worker, api.WorkerMessage, json.RawMessage) error) error {
	if w != nil {
		w.streamCtx = ctx
		defer w.closedFlag.Store(true)
	}
	if err := r.Register(w); err != nil {
		return err
	}
	defer r.Remove(w.ID, w.conn)
	for {
		_, b, err := w.conn.Read(ctx)
		if err != nil {
			return err
		}
		w.Touch()
		var envelope api.WorkerMessage
		if err = json.Unmarshal(b, &envelope); err != nil {
			continue
		}
		if envelope.WorkerID == "" {
			envelope.WorkerID = w.ID
		}
		switch envelope.Type {
		case "worker.rpc.resp":
			var resp api.WorkerRPCResponse
			if err := json.Unmarshal(b, &resp); err == nil {
				if resp.WorkerID == "" {
					resp.WorkerID = w.ID
				}
				r.HandleRPCResponse(resp)
			}
			continue
		case "worker.tunnel.data", "worker.tunnel.close":
			r.HandleTunnelFrame(w.ID, envelope.Type, b)
			continue
		case "worker.shell.data", "worker.shell.close":
			r.HandleShellFrame(w.ID, envelope.Type, b)
			continue
		case "worker.console.data", "worker.console.close":
			r.HandleConsoleFrame(w.ID, envelope.Type, b)
			continue
		}
		if handle != nil {
			if err = handle(ctx, w, envelope, b); err != nil {
				return err
			}
		}
	}
}

// NewWorker constructs an active Worker stream object.
func NewWorker(id, poolID string, capabilities map[string]interface{}, conn *websocket.Conn) *Worker {
	now := time.Now().UTC()
	w := &Worker{
		ID:           id,
		PoolID:       poolID,
		Status:       "ready",
		Capabilities: capabilities,
		ConnectedAt:  now,
		conn:         conn,
		pendingRPC:   make(map[string]chan rpcResult),
		tunnels:      make(map[string]*workerTunnel),
		shells:       make(map[string]*workerShell),
		consoles:     make(map[string]*workerConsole),
	}
	w.lastSeenUnixNano.Store(now.UnixNano())
	return w
}
