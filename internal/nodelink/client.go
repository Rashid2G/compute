package nodelink

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultInitialBackoff = 200 * time.Millisecond
	defaultMaxBackoff     = 15 * time.Second
)

// StreamHandler processes an incoming control-plane-initiated yamux stream on a node.
type StreamHandler func(ctx context.Context, hdr StreamHeader, stream net.Conn)

// EndpointAuthorizer returns the currently allocated overlay IPs for sandboxID on this node.
// Used by Client to enforce SSRF protection on incoming StreamTunnel streams.
type EndpointAuthorizer func(ctx context.Context, sandboxID string) ([]string, error)

// ClientConfig configures a node-side nodelink Client.
type ClientConfig struct {
	NodeID             string
	Logger             *slog.Logger
	YamuxConfig        *yamux.Config
	EndpointAuthorizer EndpointAuthorizer
	// OnTunnelRejected is an optional hook invoked when an incoming StreamTunnel
	// fails SSRF validation.
	OnTunnelRejected func(hdr StreamHeader, err error)
	InitialBackoff   time.Duration
	MaxBackoff       time.Duration
}

// Client is the node-side yamux client connecting to a control-plane Hub over either
// outbound WebSocket (standalone worker) or in-process PipeTransport (--mode all-in-one).
type Client struct {
	nodeID           string
	logger           *slog.Logger
	yamuxCfg         *yamux.Config
	initialBackoff   time.Duration
	maxBackoff       time.Duration
	onTunnelRejected func(hdr StreamHeader, err error)

	mu                 sync.RWMutex
	token              string
	handlers           map[StreamType]StreamHandler
	endpointAuthorizer EndpointAuthorizer
	session            *yamux.Session
	ctrlStream         net.Conn
	ctrlWriteMu        sync.Mutex
	sessionCancel      context.CancelFunc
	closed             bool

	reqSeq    atomic.Uint64
	pendingMu sync.Mutex
	pending   map[string]chan ControlEnvelope

	watchMu sync.Mutex
	watches map[string]*clientWatch

	wg sync.WaitGroup
}

// NewClient constructs a node-side nodelink Client.
func NewClient(cfg ClientConfig) *Client {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	yCfg := cfg.YamuxConfig
	if yCfg == nil {
		yCfg = defaultYamuxConfig()
	}
	initBackoff := cfg.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = defaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	return &Client{
		nodeID:             cfg.NodeID,
		logger:             logger,
		yamuxCfg:           yCfg,
		initialBackoff:     initBackoff,
		maxBackoff:         maxBackoff,
		endpointAuthorizer: cfg.EndpointAuthorizer,
		onTunnelRejected:   cfg.OnTunnelRejected,
		handlers:           make(map[StreamType]StreamHandler),
		pending:            make(map[string]chan ControlEnvelope),
		watches:            make(map[string]*clientWatch),
	}
}

// HandleStream registers a callback for incoming Hub-initiated streams of typ.
func (c *Client) HandleStream(typ StreamType, h StreamHandler) {
	c.mu.Lock()
	c.handlers[typ] = h
	c.mu.Unlock()
}

// SetEndpointAuthorizer updates the SSRF endpoint authorizer used for incoming StreamTunnel streams.
func (c *Client) SetEndpointAuthorizer(fn EndpointAuthorizer) {
	c.mu.Lock()
	c.endpointAuthorizer = fn
	c.mu.Unlock()
}

// ConnectPipe attaches the Client to an in-process net.Conn (from PipeTransport).
// It runs the exact same yamux.Client and StreamControl code path as DialWebSocket.
func (c *Client) ConnectPipe(ctx context.Context, conn net.Conn) error {
	if conn == nil {
		return errors.New("nodelink: conn is nil")
	}
	return c.attachConn(ctx, conn)
}

// DialWebSocket connects outbound to the Hub's WebSocket endpoint with exponential backoff
// retries on transient errors until connected or ctx is cancelled.
func (c *Client) DialWebSocket(ctx context.Context, wsURL, token string, tlsConfig *tls.Config) error {
	backoff := c.initialBackoff
	for {
		conn, resp, err := c.dialOnce(ctx, wsURL, token, tlsConfig)
		if err == nil {
			if attachErr := c.attachConn(ctx, conn); attachErr == nil {
				return nil
			} else {
				_ = conn.Close()
				err = attachErr
			}
		}
		// Do not retry on explicit auth rejection (401/403).
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return fmt.Errorf("%w: status %d", ErrUnauthorized, resp.StatusCode)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		c.logger.Warn("nodelink websocket dial failed; retrying",
			slog.String("node_id", c.nodeID),
			slog.String("url", wsURL),
			slog.Duration("backoff", backoff),
			slog.String("error", err.Error()),
		)

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > c.maxBackoff {
			backoff = c.maxBackoff
		}
	}
}

// SetToken updates the bearer token used for subsequent WebSocket reconnects.
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
}

func (c *Client) currentToken(fallback string) string {
	c.mu.RLock()
	tok := c.token
	c.mu.RUnlock()
	if tok != "" {
		return tok
	}
	return fallback
}

// RunWebSocket maintains a persistent outbound WebSocket connection to the Hub,
// reconnecting with exponential backoff whenever the session drops until ctx is cancelled.
// If onConnected is non-nil, it is invoked after each successful connection.
func (c *Client) RunWebSocket(ctx context.Context, wsURL, token string, tlsConfig *tls.Config, onConnected func(ctx context.Context) error) error {
	const healthySessionThreshold = 10 * time.Second
	backoff := c.initialBackoff
	firstAttempt := true

	sleepBackoff := func() error {
		timer := time.NewTimer(backoff)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > c.maxBackoff {
			backoff = c.maxBackoff
		}
		return nil
	}

	for {
		if !firstAttempt {
			if err := sleepBackoff(); err != nil {
				return err
			}
		}
		firstAttempt = false

		if err := c.DialWebSocket(ctx, wsURL, c.currentToken(token), tlsConfig); err != nil {
			return err
		}
		connectedAt := time.Now()
		if onConnected != nil {
			if err := onConnected(ctx); err != nil {
				c.logger.Warn("nodelink onConnected callback failed",
					slog.String("node_id", c.nodeID),
					slog.String("error", err.Error()),
				)
				c.resetSession()
				continue
			}
		}
		c.mu.RLock()
		sess := c.session
		c.mu.RUnlock()
		if sess == nil {
			continue
		}
		select {
		case <-ctx.Done():
			c.resetSession()
			return ctx.Err()
		case <-sess.CloseChan():
			c.resetSession()
			if time.Since(connectedAt) >= healthySessionThreshold {
				backoff = c.initialBackoff
			}
		}
	}
}

func (c *Client) dialOnce(ctx context.Context, wsURL, token string, tlsConfig *tls.Config) (net.Conn, *http.Response, error) {
	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	if c.nodeID != "" {
		headers.Set(HeaderNodeID, c.nodeID)
	}

	opts := &websocket.DialOptions{
		HTTPHeader: headers,
	}
	if tlsConfig != nil {
		opts.HTTPClient = &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: tlsConfig,
			},
		}
	}

	wsConn, resp, err := websocket.Dial(ctx, wsURL, opts)
	if err != nil {
		return nil, resp, err
	}
	wsConn.SetReadLimit(32 * 1024 * 1024)

	sessionCtx, cancel := context.WithCancel(context.Background())
	netConn := wsNetConn(sessionCtx, wsConn)
	// Wrap so closing netConn also cancels sessionCtx.
	return &cancelOnCloseConn{Conn: netConn, cancel: cancel}, resp, nil
}

func (c *Client) attachConn(ctx context.Context, conn net.Conn) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClientClosed
	}

	yCfg := *c.yamuxCfg
	sess, err := yamux.Client(conn, &yCfg)
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("create yamux client: %w", err)
	}

	ctrl, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		c.mu.Unlock()
		return fmt.Errorf("open control stream: %w", err)
	}
	if err := WriteStreamHeader(ctrl, StreamHeader{Type: StreamControl}); err != nil {
		_ = ctrl.Close()
		_ = sess.Close()
		c.mu.Unlock()
		return fmt.Errorf("write control stream header: %w", err)
	}

	// Replace any previous session.
	if c.sessionCancel != nil {
		c.sessionCancel()
	}
	if c.ctrlStream != nil {
		_ = c.ctrlStream.Close()
	}
	if c.session != nil {
		_ = c.session.Close()
	}

	sessionCtx, cancel := context.WithCancel(ctx)
	c.session = sess
	c.ctrlStream = ctrl
	c.sessionCancel = cancel
	c.mu.Unlock()

	c.wg.Add(2)
	go func() {
		defer c.wg.Done()
		c.controlReadLoop(sessionCtx, sess, ctrl)
	}()
	go func() {
		defer c.wg.Done()
		c.acceptStreamLoop(sessionCtx, sess)
	}()

	return nil
}

func (c *Client) resetSession() {
	c.mu.Lock()
	cancel := c.sessionCancel
	ctrl := c.ctrlStream
	sess := c.session
	c.sessionCancel = nil
	c.ctrlStream = nil
	c.session = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ctrl != nil {
		_ = ctrl.Close()
	}
	if sess != nil {
		_ = sess.Close()
	}
	c.failPendingAndWatches()
}

func (c *Client) controlReadLoop(ctx context.Context, sess *yamux.Session, ctrl net.Conn) {
	defer func() {
		_ = ctrl.Close()
		_ = sess.Close()
		// Only fail pending RPCs and watches if this session is still the active
		// session; otherwise a stale session closing could wipe a newer session's state.
		c.mu.RLock()
		isCurrent := c.session == sess
		c.mu.RUnlock()
		if isCurrent {
			c.failPendingAndWatches()
		}
	}()

	go func() {
		select {
		case <-ctx.Done():
			_ = ctrl.Close()
			_ = sess.Close()
		case <-sess.CloseChan():
		}
	}()

	for {
		env, err := ReadControlEnvelope(ctrl)
		if err != nil {
			return
		}
		switch env.Op {
		case OpResponse:
			c.pendingMu.Lock()
			ch, ok := c.pending[env.ID]
			if ok {
				delete(c.pending, env.ID)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- env
				close(ch)
			}

		case OpWatchEvent:
			var payload WatchEventPayload
			if err := json.Unmarshal(env.Payload, &payload); err != nil {
				continue
			}
			c.watchMu.Lock()
			w, ok := c.watches[env.ID]
			c.watchMu.Unlock()
			if ok {
				if !w.trySend(payload.Event) {
					// Slow consumer buffer full: close the watch rather than blocking
					// controlReadLoop (which would deadlock OpResponse / RenewLease).
					c.watchMu.Lock()
					if cur, exists := c.watches[env.ID]; exists && cur == w {
						delete(c.watches, env.ID)
					}
					c.watchMu.Unlock()
					w.close()
				}
			}
		}
	}
}

func (c *Client) acceptStreamLoop(ctx context.Context, sess *yamux.Session) {
	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return
		}
		c.wg.Add(1)
		go func(st net.Conn) {
			defer c.wg.Done()
			c.dispatchIncomingStream(ctx, st)
		}(stream)
	}
}

func (c *Client) dispatchIncomingStream(ctx context.Context, stream net.Conn) {
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	hdr, err := ReadStreamHeader(stream)
	if err != nil {
		_ = stream.Close()
		return
	}
	_ = stream.SetReadDeadline(time.Time{})

	c.mu.RLock()
	handler := c.handlers[hdr.Type]
	authorizer := c.endpointAuthorizer
	c.mu.RUnlock()

	if hdr.Type == StreamTunnel {
		var allowedIPs []string
		if authorizer != nil {
			allowedIPs, err = authorizer(ctx, hdr.SandboxID)
			if err != nil {
				c.logger.Warn("nodelink tunnel authorizer failed",
					slog.String("node_id", c.nodeID),
					slog.String("sandbox_id", hdr.SandboxID),
					slog.String("error", err.Error()),
				)
				if c.onTunnelRejected != nil {
					c.onTunnelRejected(hdr, err)
				}
				_ = stream.Close()
				return
			}
		}
		if err := ValidateTunnelTarget(hdr.SandboxID, hdr.TargetIP, hdr.TargetPort, allowedIPs); err != nil {
			c.logger.Warn("nodelink tunnel rejected by SSRF policy",
				slog.String("node_id", c.nodeID),
				slog.String("sandbox_id", hdr.SandboxID),
				slog.String("target_ip", hdr.TargetIP),
				slog.Int("target_port", hdr.TargetPort),
				slog.String("error", err.Error()),
			)
			if c.onTunnelRejected != nil {
				c.onTunnelRejected(hdr, err)
			}
			_ = stream.Close()
			return
		}
	}

	if handler == nil {
		_ = stream.Close()
		return
	}
	handler(ctx, hdr, stream)
}

func (c *Client) failPendingAndWatches() {
	c.pendingMu.Lock()
	for id, ch := range c.pending {
		delete(c.pending, id)
		close(ch)
	}
	c.pendingMu.Unlock()

	c.watchMu.Lock()
	watches := make([]*clientWatch, 0, len(c.watches))
	for id, w := range c.watches {
		delete(c.watches, id)
		watches = append(watches, w)
	}
	c.watchMu.Unlock()
	for _, w := range watches {
		w.close()
	}
}

func (c *Client) callControl(ctx context.Context, op ControlOp, reqPayload any, customID string) (ControlEnvelope, error) {
	c.mu.RLock()
	ctrl := c.ctrlStream
	sess := c.session
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return ControlEnvelope{}, ErrClientClosed
	}
	if ctrl == nil || sess == nil {
		return ControlEnvelope{}, ErrNodeNotConnected
	}

	id := customID
	if id == "" {
		id = strconv.FormatUint(c.reqSeq.Add(1), 10)
	}

	var raw json.RawMessage
	if reqPayload != nil {
		var err error
		raw, err = json.Marshal(reqPayload)
		if err != nil {
			return ControlEnvelope{}, fmt.Errorf("marshal %s payload: %w", op, err)
		}
	}

	respCh := make(chan ControlEnvelope, 1)
	c.pendingMu.Lock()
	c.pending[id] = respCh
	c.pendingMu.Unlock()

	c.ctrlWriteMu.Lock()
	writeErr := WriteControlEnvelope(ctrl, ControlEnvelope{
		ID:      id,
		Op:      op,
		Payload: raw,
	})
	c.ctrlWriteMu.Unlock()

	if writeErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ControlEnvelope{}, writeErr
	}

	select {
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ControlEnvelope{}, ctx.Err()
	case <-sess.CloseChan():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return ControlEnvelope{}, ErrNodeNotConnected
	case resp, ok := <-respCh:
		if !ok {
			return ControlEnvelope{}, ErrNodeNotConnected
		}
		if resp.Error != "" {
			return resp, decodeRemoteError(resp.Code, resp.Error)
		}
		return resp, nil
	}
}

// Register registers or updates this node with the control plane.
func (c *Client) Register(ctx context.Context, node model.Node) (RegisterResponse, error) {
	resp, err := c.callControl(ctx, OpRegister, RegisterRequest{Node: node}, "")
	if err != nil {
		return RegisterResponse{}, err
	}
	var out RegisterResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return RegisterResponse{}, fmt.Errorf("decode register response: %w", err)
	}
	return out, nil
}

// ListSnapshot fetches a node-scoped snapshot of desired objects and the consistent RV.
func (c *Client) ListSnapshot(ctx context.Context, kinds []model.ObjectKind, includeDeleting bool) (ListSnapshotResponse, error) {
	resp, err := c.callControl(ctx, OpListSnapshot, ListSnapshotRequest{
		Kinds:           kinds,
		IncludeDeleting: includeDeleting,
	}, "")
	if err != nil {
		return ListSnapshotResponse{}, err
	}
	var out ListSnapshotResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return ListSnapshotResponse{}, fmt.Errorf("decode list_snapshot response: %w", err)
	}
	return out, nil
}

// Watch opens a node-scoped watch subscription starting at sinceRV.
// The returned channel closes when ctx is cancelled or the session disconnects.
func (c *Client) Watch(ctx context.Context, kinds []model.ObjectKind, sinceRV int64) (<-chan model.WatchEvent, error) {
	subID := "w_" + strconv.FormatUint(c.reqSeq.Add(1), 10)
	w := newClientWatch(128)

	c.watchMu.Lock()
	c.watches[subID] = w
	c.watchMu.Unlock()

	if _, err := c.callControl(ctx, OpWatch, WatchRequest{
		Kinds:   kinds,
		SinceRV: sinceRV,
	}, subID); err != nil {
		c.watchMu.Lock()
		delete(c.watches, subID)
		c.watchMu.Unlock()
		w.close()
		return nil, err
	}

	// Unsubscribe cleanly when caller cancels ctx.
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		select {
		case <-ctx.Done():
		case <-w.done:
			return
		}
		c.watchMu.Lock()
		cur, exists := c.watches[subID]
		if exists && cur == w {
			delete(c.watches, subID)
		}
		c.watchMu.Unlock()
		if exists && cur == w {
			cur.close()
		}
		// Best-effort notify Hub to cancel server-side watch.
		unwatchCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = c.callControl(unwatchCtx, OpUnwatch, nil, subID)
	}()

	return w.ch, nil
}

// RenewLease renews this node's NodeLease on the control plane.
func (c *Client) RenewLease(ctx context.Context, holderID string, leaseDurationSec int) (model.NodeLease, error) {
	resp, err := c.callControl(ctx, OpRenewLease, RenewLeaseRequest{
		NodeID:           c.nodeID,
		HolderID:         holderID,
		LeaseDurationSec: leaseDurationSec,
	}, "")
	if err != nil {
		return model.NodeLease{}, err
	}
	var out RenewLeaseResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return model.NodeLease{}, fmt.Errorf("decode renew_lease response: %w", err)
	}
	return out.Lease, nil
}

// ReportStatus updates Status and Phase on a resource under OCC.
func (c *Client) ReportStatus(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, status any, phase string) (int64, error) {
	var statusRaw json.RawMessage
	if status != nil {
		var err error
		statusRaw, err = json.Marshal(status)
		if err != nil {
			return 0, fmt.Errorf("marshal status: %w", err)
		}
	}
	resp, err := c.callControl(ctx, OpReportStatus, ReportStatusRequest{
		Kind:       kind,
		ID:         id,
		ExpectedRV: expectedRV,
		Status:     statusRaw,
		Phase:      phase,
	}, "")
	if err != nil {
		return 0, err
	}
	var out ReportStatusResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return 0, fmt.Errorf("decode report_status response: %w", err)
	}
	return out.ResourceVersion, nil
}

// RemoveFinalizer removes a named finalizer from a resource under OCC.
func (c *Client) RemoveFinalizer(ctx context.Context, kind model.ObjectKind, id string, expectedRV int64, finalizer string) (int64, error) {
	resp, err := c.callControl(ctx, OpRemoveFinalizer, RemoveFinalizerRequest{
		Kind:       kind,
		ID:         id,
		ExpectedRV: expectedRV,
		Finalizer:  finalizer,
	}, "")
	if err != nil {
		return 0, err
	}
	var out RemoveFinalizerResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return 0, fmt.Errorf("decode remove_finalizer response: %w", err)
	}
	return out.ResourceVersion, nil
}

// Close shuts down the Client session and waits for background goroutines.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	c.resetSession()
	c.wg.Wait()
	return nil
}

func decodeRemoteError(code, msg string) error {
	switch strings.ToLower(code) {
	case "conflict":
		return fmt.Errorf("%w: %s", store.ErrConflict, msg)
	case "not_found":
		return fmt.Errorf("%w: %s", store.ErrNotFound, msg)
	case "already_exists":
		return fmt.Errorf("%w: %s", store.ErrAlreadyExists, msg)
	case "unauthorized":
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	default:
		return errors.New(msg)
	}
}

type cancelOnCloseConn struct {
	net.Conn
	once   sync.Once
	cancel context.CancelFunc
}

func (c *cancelOnCloseConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.cancel)
	return err
}

type clientWatch struct {
	mu       sync.RWMutex
	ch       chan model.WatchEvent
	done     chan struct{}
	doneOnce sync.Once
	closed   bool
}

func newClientWatch(buf int) *clientWatch {
	return &clientWatch{
		ch:   make(chan model.WatchEvent, buf),
		done: make(chan struct{}),
	}
}

func (w *clientWatch) trySend(ev model.WatchEvent) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return false
	}
	select {
	case w.ch <- ev:
		return true
	default:
		return false
	}
}

func (w *clientWatch) close() {
	w.doneOnce.Do(func() { close(w.done) })
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
	w.mu.Unlock()
}
