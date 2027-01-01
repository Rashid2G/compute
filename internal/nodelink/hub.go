package nodelink

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// HeaderNodeID carries the node identifier on outbound WebSocket connections.
	HeaderNodeID = "X-Compute-Node-ID"

	modeWebSocket = "websocket"
	modePipe      = "pipe"

	defaultLeaseDurationSec = 15
)

// TokenValidator optionally overrides default Hub WebSocket authentication.
// It returns the authenticated nodeID and optional NodeToken record.
type TokenValidator func(ctx context.Context, r *http.Request) (nodeID string, token *model.NodeToken, err error)

// HubConfig configures a control-plane nodelink Hub.
type HubConfig struct {
	Store          *store.Store
	Metrics        *telemetry.ComputeMetrics
	Logger         *slog.Logger
	TokenValidator TokenValidator
	AcceptOptions  *websocket.AcceptOptions
	YamuxConfig    *yamux.Config
}

type nodeSession struct {
	nodeID      string
	mode        string
	session     *yamux.Session
	cancel      context.CancelFunc
	token       *model.NodeToken
	connectedAt time.Time
}

// Hub is the control-plane yamux-over-WebSocket and in-process Pipe transport server.
type Hub struct {
	store          *store.Store
	metrics        *telemetry.ComputeMetrics
	logger         *slog.Logger
	tokenValidator TokenValidator
	acceptOpts     *websocket.AcceptOptions
	yamuxCfg       *yamux.Config

	mu       sync.RWMutex
	sessions map[string]*nodeSession
	closed   bool
	wg       sync.WaitGroup
}

// NewHub constructs a control-plane Hub backed by store.Store.
func NewHub(cfg HubConfig) *Hub {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	yCfg := cfg.YamuxConfig
	if yCfg == nil {
		yCfg = defaultYamuxConfig()
	}
	return &Hub{
		store:          cfg.Store,
		metrics:        cfg.Metrics,
		logger:         logger,
		tokenValidator: cfg.TokenValidator,
		acceptOpts:     cfg.AcceptOptions,
		yamuxCfg:       yCfg,
		sessions:       make(map[string]*nodeSession),
	}
}

// HTTPHandler returns an http.Handler accepting outbound worker WebSocket connections.
// It authenticates via Authorization: Bearer <node-token> (validated against store.Store)
// or TLS client certificates, upgrades the connection, and serves a yamux.Server session.
func (h *Hub) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.RLock()
		closed := h.closed
		h.mu.RUnlock()
		if closed {
			http.Error(w, "hub closed", http.StatusServiceUnavailable)
			return
		}

		nodeID, tok, err := h.authenticateRequest(r.Context(), r)
		if err != nil {
			h.logger.Warn("nodelink websocket auth failed",
				slog.String("remote_addr", r.RemoteAddr),
				slog.String("error", err.Error()),
			)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		wsConn, err := websocket.Accept(w, r, h.acceptOpts)
		if err != nil {
			h.logger.Warn("nodelink websocket accept failed",
				slog.String("node_id", nodeID),
				slog.String("error", err.Error()),
			)
			return
		}
		// Bound WebSocket message size to prevent unbounded memory growth while
		// still permitting full yamux frames and 16 MiB binary/control frames.
		wsConn.SetReadLimit(32 * 1024 * 1024)

		sessionCtx, cancel := context.WithCancel(context.Background())
		netConn := wsNetConn(sessionCtx, wsConn)

		ns, err := h.attachSession(sessionCtx, cancel, nodeID, modeWebSocket, netConn, tok)
		if err != nil {
			cancel()
			_ = wsConn.Close(websocket.StatusInternalError, "session init failed")
			return
		}

		// Keep the HTTP handler alive until the yamux session terminates.
		<-ns.session.CloseChan()
	})
}

// AttachInProcess attaches an embedded nodeagent connection (from PipeTransport) to the Hub.
// It uses the exact same yamux.Server session code path as remote WebSocket workers.
func (h *Hub) AttachInProcess(ctx context.Context, nodeID string, conn net.Conn) error {
	if strings.TrimSpace(nodeID) == "" {
		return errors.New("nodelink: nodeID is required")
	}
	if conn == nil {
		return errors.New("nodelink: conn is nil")
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	if _, err := h.attachSession(sessionCtx, cancel, nodeID, modePipe, conn, nil); err != nil {
		cancel()
		return err
	}
	return nil
}

func (h *Hub) attachSession(
	ctx context.Context,
	cancel context.CancelFunc,
	nodeID, mode string,
	conn net.Conn,
	tok *model.NodeToken,
) (*nodeSession, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrHubClosed
	}

	yCfg := *h.yamuxCfg
	sess, err := yamux.Server(conn, &yCfg)
	if err != nil {
		h.mu.Unlock()
		return nil, fmt.Errorf("create yamux server: %w", err)
	}

	ns := &nodeSession{
		nodeID:      nodeID,
		mode:        mode,
		session:     sess,
		cancel:      cancel,
		token:       tok,
		connectedAt: time.Now().UTC(),
	}

	// Replace any existing stale session for this nodeID cleanly.
	if prev, ok := h.sessions[nodeID]; ok {
		prev.cancel()
		_ = prev.session.Close()
	}
	h.sessions[nodeID] = ns
	h.updateConnectedMetricsLocked()
	h.wg.Add(1)
	h.mu.Unlock()

	go func() {
		defer h.wg.Done()
		defer h.removeSession(ns)
		h.serveNodeSession(ctx, ns)
	}()

	return ns, nil
}

func (h *Hub) removeSession(ns *nodeSession) {
	ns.cancel()
	_ = ns.session.Close()

	h.mu.Lock()
	if cur, ok := h.sessions[ns.nodeID]; ok && cur == ns {
		delete(h.sessions, ns.nodeID)
	}
	h.updateConnectedMetricsLocked()
	h.mu.Unlock()
}

func (h *Hub) updateConnectedMetricsLocked() {
	if h.metrics == nil || h.metrics.NodeLinkConnectedNodes == nil {
		return
	}
	var wsCount, pipeCount int
	for _, s := range h.sessions {
		switch s.mode {
		case modeWebSocket:
			wsCount++
		case modePipe:
			pipeCount++
		}
	}
	h.metrics.NodeLinkConnectedNodes.Set(float64(wsCount), modeWebSocket)
	h.metrics.NodeLinkConnectedNodes.Set(float64(pipeCount), modePipe)
}

func (h *Hub) serveNodeSession(ctx context.Context, ns *nodeSession) {
	// Close the yamux session if ctx is cancelled.
	go func() {
		select {
		case <-ctx.Done():
			_ = ns.session.Close()
		case <-ns.session.CloseChan():
		}
	}()

	for {
		stream, err := ns.session.AcceptStream()
		if err != nil {
			return
		}
		h.wg.Add(1)
		go func(st net.Conn) {
			defer h.wg.Done()
			h.handleIncomingStream(ctx, ns, st)
		}(stream)
	}
}

func (h *Hub) handleIncomingStream(ctx context.Context, ns *nodeSession, raw net.Conn) {
	_ = raw.SetReadDeadline(time.Now().Add(10 * time.Second))
	hdr, err := ReadStreamHeader(raw)
	if err != nil {
		_ = raw.Close()
		return
	}
	_ = raw.SetReadDeadline(time.Time{})

	stream := h.trackStream(hdr.Type, raw)
	defer stream.Close()

	switch hdr.Type {
	case StreamControl:
		h.serveControlStream(ctx, ns, stream)
	default:
		h.logger.Warn("nodelink hub received unsupported client-initiated stream type",
			slog.String("node_id", ns.nodeID),
			slog.String("stream_type", string(hdr.Type)),
		)
	}
}

func (h *Hub) serveControlStream(ctx context.Context, ns *nodeSession, stream net.Conn) {
	ctrlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var writeMu sync.Mutex
	send := func(env ControlEnvelope) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteControlEnvelope(stream, env)
	}

	var watchMu sync.Mutex
	watchCancels := make(map[string]context.CancelFunc)
	defer func() {
		watchMu.Lock()
		for _, fn := range watchCancels {
			fn()
		}
		watchMu.Unlock()
	}()

	for {
		env, err := ReadControlEnvelope(stream)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				h.logger.Debug("nodelink control stream read ended",
					slog.String("node_id", ns.nodeID),
					slog.String("error", err.Error()),
				)
			}
			return
		}

		switch env.Op {
		case OpRegister:
			resp, code, opErr := h.handleRegister(ctrlCtx, ns, env.Payload)
			_ = send(buildResponse(env.ID, resp, code, opErr))

		case OpListSnapshot:
			resp, code, opErr := h.handleListSnapshot(ctrlCtx, ns, env.Payload)
			_ = send(buildResponse(env.ID, resp, code, opErr))

		case OpWatch:
			wCtx, wCancel := context.WithCancel(ctrlCtx)
			evCh, code, opErr := h.handleWatch(wCtx, ns, env.Payload)
			if opErr != nil {
				wCancel()
				_ = send(buildResponse(env.ID, nil, code, opErr))
				continue
			}

			watchMu.Lock()
			if old, exists := watchCancels[env.ID]; exists {
				old()
			}
			watchCancels[env.ID] = wCancel
			watchMu.Unlock()

			if err := send(buildResponse(env.ID, map[string]bool{"ok": true}, "", nil)); err != nil {
				wCancel()
				return
			}

			subID := env.ID
			h.wg.Add(1)
			go func() {
				defer h.wg.Done()
				defer func() {
					watchMu.Lock()
					delete(watchCancels, subID)
					watchMu.Unlock()
					wCancel()
				}()
				for {
					select {
					case <-wCtx.Done():
						return
					case ev, ok := <-evCh:
						if !ok {
							return
						}
						payload, err := json.Marshal(WatchEventPayload{Event: ev})
						if err != nil {
							continue
						}
						if err := send(ControlEnvelope{
							ID:      subID,
							Op:      OpWatchEvent,
							Payload: payload,
						}); err != nil {
							return
						}
					}
				}
			}()

		case OpUnwatch:
			watchMu.Lock()
			if fn, ok := watchCancels[env.ID]; ok {
				fn()
				delete(watchCancels, env.ID)
			}
			watchMu.Unlock()
			_ = send(buildResponse(env.ID, map[string]bool{"ok": true}, "", nil))

		case OpRenewLease:
			resp, code, opErr := h.handleRenewLease(ctrlCtx, ns, env.Payload)
			_ = send(buildResponse(env.ID, resp, code, opErr))

		case OpReportStatus:
			resp, code, opErr := h.handleReportStatus(ctrlCtx, ns, env.Payload)
			_ = send(buildResponse(env.ID, resp, code, opErr))

		case OpRemoveFinalizer:
			resp, code, opErr := h.handleRemoveFinalizer(ctrlCtx, ns, env.Payload)
			_ = send(buildResponse(env.ID, resp, code, opErr))

		default:
			_ = send(buildResponse(env.ID, nil, "invalid", fmt.Errorf("unknown control op %q", env.Op)))
		}
	}
}

func (h *Hub) handleRegister(ctx context.Context, ns *nodeSession, raw json.RawMessage) (any, string, error) {
	if h.store == nil {
		return nil, "internal", errors.New("hub store not configured")
	}
	var req RegisterRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, "invalid", fmt.Errorf("decode register request: %w", err)
	}

	node := req.Node
	node.ID = ns.nodeID
	if node.Name == "" {
		if node.Status.Hostname != "" {
			node.Name = node.Status.Hostname
		} else {
			node.Name = ns.nodeID
		}
	}
	if ns.token != nil {
		if node.Spec.PoolID == "" && ns.token.PoolID != "" {
			node.Spec.PoolID = ns.token.PoolID
		}
		if len(ns.token.Labels) > 0 {
			if node.Labels == nil {
				node.Labels = make(map[string]string, len(ns.token.Labels))
			}
			for k, v := range ns.token.Labels {
				if _, exists := node.Labels[k]; !exists {
					node.Labels[k] = v
				}
			}
		}
	}

	var persisted model.Node
	for attempt := 0; attempt < 5; attempt++ {
		var existing model.Node
		err := h.store.Get(ctx, model.KindNode, ns.nodeID, &existing)
		if errors.Is(err, store.ErrNotFound) {
			createNode := node
			if err := h.store.Create(ctx, model.KindNode, &createNode); err != nil {
				if errors.Is(err, store.ErrAlreadyExists) {
					continue
				}
				return nil, mapStoreErrorCode(err), err
			}
			persisted = createNode
			break
		} else if err != nil {
			return nil, mapStoreErrorCode(err), err
		}

		// Node already exists; merge any worker-reported labels into Meta and Spec,
		// then update observed status under OCC while preserving control-plane-owned
		// NodeStatus.Allocated and Conditions.
		rv := existing.ResourceVersion
		mergedLabels := make(map[string]string)
		for k, v := range node.Labels {
			mergedLabels[k] = v
		}
		for k, v := range node.Spec.Labels {
			mergedLabels[k] = v
		}
		if len(mergedLabels) > 0 {
			newRV, uErr := h.store.UpdateMeta(ctx, model.KindNode, ns.nodeID, rv, func(meta *model.ObjectMeta) error {
				if meta.Labels == nil {
					meta.Labels = make(map[string]string, len(mergedLabels))
				}
				for k, v := range mergedLabels {
					meta.Labels[k] = v
				}
				return nil
			})
			if errors.Is(uErr, store.ErrConflict) {
				continue
			}
			if uErr != nil {
				return nil, mapStoreErrorCode(uErr), uErr
			}
			rv = newRV

			newRV, uErr = h.store.UpdateSpec(ctx, model.KindNode, ns.nodeID, rv, func(cur json.RawMessage) (any, error) {
				var spec model.NodeSpec
				if err := json.Unmarshal(cur, &spec); err != nil {
					return nil, err
				}
				if spec.Labels == nil {
					spec.Labels = make(map[string]string, len(mergedLabels))
				}
				for k, v := range mergedLabels {
					spec.Labels[k] = v
				}
				return spec, nil
			})
			if errors.Is(uErr, store.ErrConflict) {
				continue
			}
			if uErr != nil {
				return nil, mapStoreErrorCode(uErr), uErr
			}
			rv = newRV
		}

		mergedStatus := node.Status
		// Preserve scheduler-owned Allocated and controller-owned Conditions.
		mergedStatus.Allocated = existing.Status.Allocated
		if len(existing.Status.Conditions) > 0 {
			mergedStatus.Conditions = append([]model.Condition(nil), existing.Status.Conditions...)
		}

		if _, err := h.store.UpdateStatus(ctx, model.KindNode, ns.nodeID, rv, mergedStatus, mergedStatus.Phase); err != nil {
			if errors.Is(err, store.ErrConflict) {
				continue
			}
			return nil, mapStoreErrorCode(err), err
		}
		if err := h.store.Get(ctx, model.KindNode, ns.nodeID, &persisted); err != nil {
			return nil, mapStoreErrorCode(err), err
		}
		break
	}
	if persisted.ID == "" {
		return nil, "conflict", store.ErrConflict
	}

	// Mint a durable per-node credential when the worker authenticated with an
	// expiring bootstrap/enrollment token so reconnects survive past the 24h TTL.
	var durableToken string
	if ns.token != nil && !ns.token.ExpiresAt.IsZero() {
		if minted, mErr := h.mintDurableNodeToken(ctx, ns.nodeID, ns.token); mErr == nil {
			durableToken = minted
		} else {
			h.logger.Warn("failed to mint durable node token",
				slog.String("node_id", ns.nodeID),
				slog.String("error", mErr.Error()),
			)
		}
	}

	latestRV, err := h.store.LatestResourceVersion(ctx)
	if err != nil {
		return nil, "internal", err
	}
	return RegisterResponse{Node: persisted, LatestRV: latestRV, NodeToken: durableToken}, "", nil
}

func (h *Hub) mintDurableNodeToken(ctx context.Context, nodeID string, source *model.NodeToken) (string, error) {
	plaintext, hash, err := GenerateToken()
	if err != nil {
		return "", err
	}
	tokID := "ntk_cred_" + nodeID
	labels := make(map[string]string, len(source.Labels))
	for k, v := range source.Labels {
		labels[k] = v
	}
	for attempt := 0; attempt < 3; attempt++ {
		var existing model.NodeToken
		err := h.store.Get(ctx, model.KindNodeToken, tokID, &existing)
		if errors.Is(err, store.ErrNotFound) {
			tok := model.NodeToken{
				ObjectMeta: model.ObjectMeta{
					ID:   tokID,
					Name: "node-credential-" + nodeID,
				},
				TokenHash:    hash,
				PoolID:       source.PoolID,
				Labels:       labels,
				SingleUse:    false,
				UsedByNodeID: nodeID,
				// Zero ExpiresAt indicates a durable per-node credential bound to nodeID.
			}
			if cErr := h.store.Create(ctx, model.KindNodeToken, &tok); cErr != nil {
				if errors.Is(cErr, store.ErrAlreadyExists) {
					continue
				}
				return "", cErr
			}
			return plaintext, nil
		}
		if err != nil {
			return "", err
		}
		_, uErr := h.store.UpdateSpec(ctx, model.KindNodeToken, tokID, existing.ResourceVersion, func(cur json.RawMessage) (any, error) {
			var m map[string]any
			if err := json.Unmarshal(cur, &m); err != nil {
				return nil, err
			}
			m["token_hash"] = hash
			m["used_by_node_id"] = nodeID
			m["single_use"] = false
			delete(m, "expires_at")
			return m, nil
		})
		if errors.Is(uErr, store.ErrConflict) {
			continue
		}
		if uErr != nil {
			return "", uErr
		}
		return plaintext, nil
	}
	return "", store.ErrConflict
}

func (h *Hub) handleListSnapshot(ctx context.Context, ns *nodeSession, raw json.RawMessage) (any, string, error) {
	if h.store == nil {
		return nil, "internal", errors.New("hub store not configured")
	}
	var req ListSnapshotRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, "invalid", fmt.Errorf("decode list_snapshot request: %w", err)
		}
	}
	kinds := req.Kinds
	if len(kinds) == 0 {
		kinds = DefaultNodeWatchKinds()
	}

	items := make(map[model.ObjectKind][]json.RawMessage, len(kinds))
	var minRV int64
	for i, kind := range kinds {
		filter := store.ListFilter{
			IncludeDeleting: req.IncludeDeleting,
		}
		if isNodeScopedKind(kind) {
			filter.NodeID = ns.nodeID
		}
		list, rv, err := h.store.List(ctx, kind, filter)
		if err != nil {
			return nil, mapStoreErrorCode(err), err
		}
		items[kind] = list
		if i == 0 || rv < minRV {
			minRV = rv
		}
	}

	return ListSnapshotResponse{
		Items:           items,
		ResourceVersion: minRV,
	}, "", nil
}

func (h *Hub) handleWatch(ctx context.Context, ns *nodeSession, raw json.RawMessage) (<-chan model.WatchEvent, string, error) {
	if h.store == nil {
		return nil, "internal", errors.New("hub store not configured")
	}
	var req WatchRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, "invalid", fmt.Errorf("decode watch request: %w", err)
		}
	}
	kinds := req.Kinds
	if len(kinds) == 0 {
		kinds = DefaultNodeWatchKinds()
	}
	kindSet := make(map[model.ObjectKind]struct{}, len(kinds))
	for _, k := range kinds {
		kindSet[k] = struct{}{}
	}

	rawCh, err := h.store.Watch(ctx, store.WatchFilter{}, req.SinceRV)
	if err != nil {
		return nil, mapStoreErrorCode(err), err
	}

	// Track sandboxes currently known to belong to this node so that if a
	// sandbox's Binding.NodeID switches to another node (e.g. cold migration),
	// we emit a synthetic DELETED event to this node to tear down its local VM.
	sentSandboxes := make(map[string]struct{})
	if _, watchingSandboxes := kindSet[model.KindSandbox]; watchingSandboxes {
		if existing, _, lErr := store.ListTyped[model.Sandbox](ctx, h.store, model.KindSandbox, store.ListFilter{
			NodeID:          ns.nodeID,
			IncludeDeleting: true,
		}); lErr == nil {
			for _, s := range existing {
				sentSandboxes[s.ID] = struct{}{}
			}
		}
	}

	filtered := make(chan model.WatchEvent, 128)
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer close(filtered)
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-rawCh:
				if !ok {
					return
				}
				if ev.Type == store.WatchEventClosed {
					select {
					case filtered <- ev:
					case <-ctx.Done():
					}
					return
				}
				if ev.Kind == model.KindSandbox {
					if _, want := kindSet[model.KindSandbox]; !want {
						continue
					}
					if ev.NodeID == ns.nodeID {
						if ev.Type == model.WatchEventDeleted {
							delete(sentSandboxes, ev.ObjectID)
						} else {
							sentSandboxes[ev.ObjectID] = struct{}{}
						}
					} else if _, wasSent := sentSandboxes[ev.ObjectID]; wasSent {
						delete(sentSandboxes, ev.ObjectID)
						ev = model.WatchEvent{
							Type:            model.WatchEventDeleted,
							Kind:            model.KindSandbox,
							ObjectID:        ev.ObjectID,
							NodeID:          ns.nodeID,
							ResourceVersion: ev.ResourceVersion,
						}
					} else {
						continue
					}
				} else if !isEventRelevantToNode(ev, ns.nodeID, kindSet) {
					continue
				}
				select {
				case filtered <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return filtered, "", nil
}

func (h *Hub) handleRenewLease(ctx context.Context, ns *nodeSession, raw json.RawMessage) (any, string, error) {
	if h.store == nil {
		return nil, "internal", errors.New("hub store not configured")
	}
	var req RenewLeaseRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, "invalid", fmt.Errorf("decode renew_lease request: %w", err)
		}
	}
	if req.NodeID != "" && req.NodeID != ns.nodeID {
		return nil, "unauthorized", fmt.Errorf("%w: node %s cannot renew lease for %s", ErrUnauthorized, ns.nodeID, req.NodeID)
	}
	holderID := req.HolderID
	if holderID == "" {
		holderID = ns.nodeID
	}
	dur := req.LeaseDurationSec
	if dur <= 0 {
		dur = defaultLeaseDurationSec
	}

	leaseID := "nls_" + ns.nodeID
	now := time.Now().UTC()

	for attempt := 0; attempt < 3; attempt++ {
		var existing model.NodeLease
		err := h.store.Get(ctx, model.KindNodeLease, leaseID, &existing)
		if errors.Is(err, store.ErrNotFound) {
			lease := model.NodeLease{
				ObjectMeta: model.ObjectMeta{
					ID:   leaseID,
					Name: ns.nodeID,
				},
				Spec: model.NodeLeaseSpec{
					NodeID:           ns.nodeID,
					HolderID:         holderID,
					LeaseDurationSec: dur,
					RenewTime:        now,
					Transitions:      1,
				},
			}
			if err := h.store.Create(ctx, model.KindNodeLease, &lease); err != nil {
				if errors.Is(err, store.ErrAlreadyExists) {
					continue
				}
				return nil, mapStoreErrorCode(err), err
			}
			return RenewLeaseResponse{Lease: lease}, "", nil
		}
		if err != nil {
			return nil, mapStoreErrorCode(err), err
		}

		_, err = h.store.UpdateSpec(ctx, model.KindNodeLease, leaseID, existing.ResourceVersion, func(cur json.RawMessage) (any, error) {
			var spec model.NodeLeaseSpec
			if err := json.Unmarshal(cur, &spec); err != nil {
				return nil, err
			}
			if spec.HolderID != holderID {
				spec.Transitions++
			}
			spec.NodeID = ns.nodeID
			spec.HolderID = holderID
			spec.LeaseDurationSec = dur
			spec.RenewTime = now
			return spec, nil
		})
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, mapStoreErrorCode(err), err
		}

		var updated model.NodeLease
		if err := h.store.Get(ctx, model.KindNodeLease, leaseID, &updated); err != nil {
			return nil, mapStoreErrorCode(err), err
		}
		return RenewLeaseResponse{Lease: updated}, "", nil
	}

	return nil, "conflict", store.ErrConflict
}

func (h *Hub) handleReportStatus(ctx context.Context, ns *nodeSession, raw json.RawMessage) (any, string, error) {
	if h.store == nil {
		return nil, "internal", errors.New("hub store not configured")
	}
	var req ReportStatusRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, "invalid", fmt.Errorf("decode report_status request: %w", err)
	}
	if req.Kind == "" || req.ID == "" {
		return nil, "invalid", errors.New("kind and id are required")
	}
	if err := h.authorizeNodeMutation(ctx, ns.nodeID, req.Kind, req.ID); err != nil {
		return nil, mapStoreErrorCode(err), err
	}

	var statusObj any
	if len(req.Status) > 0 {
		statusObj = req.Status
	}
	newRV, err := h.store.UpdateStatus(ctx, req.Kind, req.ID, req.ExpectedRV, statusObj, req.Phase)
	if err != nil {
		return nil, mapStoreErrorCode(err), err
	}
	return ReportStatusResponse{ResourceVersion: newRV}, "", nil
}

func (h *Hub) handleRemoveFinalizer(ctx context.Context, ns *nodeSession, raw json.RawMessage) (any, string, error) {
	if h.store == nil {
		return nil, "internal", errors.New("hub store not configured")
	}
	var req RemoveFinalizerRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, "invalid", fmt.Errorf("decode remove_finalizer request: %w", err)
	}
	if req.Kind == "" || req.ID == "" || strings.TrimSpace(req.Finalizer) == "" {
		return nil, "invalid", errors.New("kind, id, and finalizer are required")
	}
	if err := h.authorizeNodeMutation(ctx, ns.nodeID, req.Kind, req.ID); err != nil {
		return nil, mapStoreErrorCode(err), err
	}

	newRV, err := h.store.UpdateMeta(ctx, req.Kind, req.ID, req.ExpectedRV, func(meta *model.ObjectMeta) error {
		meta.RemoveFinalizer(req.Finalizer)
		return nil
	})
	if err != nil {
		return nil, mapStoreErrorCode(err), err
	}
	return RemoveFinalizerResponse{ResourceVersion: newRV}, "", nil
}

func (h *Hub) authorizeNodeMutation(ctx context.Context, nodeID string, kind model.ObjectKind, id string) error {
	switch kind {
	case model.KindNode:
		if id != nodeID {
			return fmt.Errorf("%w: node %s cannot mutate node %s", ErrUnauthorized, nodeID, id)
		}
		return nil
	case model.KindSandbox:
		var sbx model.Sandbox
		if err := h.store.Get(ctx, model.KindSandbox, id, &sbx); err != nil {
			return err
		}
		if sbx.Binding == nil || sbx.Binding.NodeID != nodeID {
			return fmt.Errorf("%w: sandbox %s is not bound to node %s", ErrUnauthorized, id, nodeID)
		}
		return nil
	case model.KindNetworkEndpoint:
		var ep model.NetworkEndpoint
		if err := h.store.Get(ctx, model.KindNetworkEndpoint, id, &ep); err != nil {
			return err
		}
		if ep.Spec.NodeID != nodeID {
			return fmt.Errorf("%w: endpoint %s is not on node %s", ErrUnauthorized, id, nodeID)
		}
		return nil
	case model.KindVolume:
		var vol model.Volume
		if err := h.store.Get(ctx, model.KindVolume, id, &vol); err != nil {
			return err
		}
		if vol.Binding == nil || vol.Binding.NodeID != nodeID {
			return fmt.Errorf("%w: volume %s is not bound to node %s", ErrUnauthorized, id, nodeID)
		}
		return nil
	case model.KindVolumeAttachment:
		var va model.VolumeAttachment
		if err := h.store.Get(ctx, model.KindVolumeAttachment, id, &va); err != nil {
			return err
		}
		if va.Spec.NodeID != nodeID {
			return fmt.Errorf("%w: volume attachment %s is not on node %s", ErrUnauthorized, id, nodeID)
		}
		return nil
	case model.KindVolumeSnapshot:
		var snap model.VolumeSnapshot
		if err := h.store.Get(ctx, model.KindVolumeSnapshot, id, &snap); err != nil {
			return err
		}
		if snap.Spec.NodeID == "" || snap.Spec.NodeID != nodeID {
			return fmt.Errorf("%w: volume snapshot %s is not on node %s", ErrUnauthorized, id, nodeID)
		}
		return nil
	case model.KindPortForward:
		var pf model.PortForward
		if err := h.store.Get(ctx, model.KindPortForward, id, &pf); err != nil {
			return err
		}
		if pf.Spec.NodeID == "" || pf.Spec.NodeID != nodeID {
			return fmt.Errorf("%w: port forward %s is not on node %s", ErrUnauthorized, id, nodeID)
		}
		return nil
	default:
		return fmt.Errorf("%w: node %s cannot mutate %s/%s", ErrUnauthorized, nodeID, kind, id)
	}
}

// OpenExec opens a raw binary StreamExec yamux stream to nodeID.
func (h *Hub) OpenExec(ctx context.Context, nodeID string, hdr StreamHeader) (net.Conn, error) {
	hdr.Type = StreamExec
	return h.openStream(ctx, nodeID, hdr)
}

// OpenConsole opens a raw binary StreamConsole PTY yamux stream to nodeID.
func (h *Hub) OpenConsole(ctx context.Context, nodeID string, hdr StreamHeader) (net.Conn, error) {
	hdr.Type = StreamConsole
	return h.openStream(ctx, nodeID, hdr)
}

// OpenTunnel opens a raw bidirectional TCP StreamTunnel yamux stream to a sandbox endpoint
// on nodeID after enforcing SSRF and endpoint ownership validation.
func (h *Hub) OpenTunnel(ctx context.Context, nodeID, sandboxID, targetIP string, targetPort int) (net.Conn, error) {
	allowedIPs, err := h.authorizedSandboxIPs(ctx, nodeID, sandboxID)
	if err != nil {
		return nil, err
	}
	if err := ValidateTunnelTarget(sandboxID, targetIP, targetPort, allowedIPs); err != nil {
		return nil, err
	}
	hdr := StreamHeader{
		Type:       StreamTunnel,
		SandboxID:  sandboxID,
		TargetIP:   targetIP,
		TargetPort: targetPort,
	}
	return h.openStream(ctx, nodeID, hdr)
}

// OpenDiskTransfer opens a raw binary StreamDiskTransfer yamux stream to nodeID.
func (h *Hub) OpenDiskTransfer(ctx context.Context, nodeID string, hdr StreamHeader) (net.Conn, error) {
	hdr.Type = StreamDiskTransfer
	return h.openStream(ctx, nodeID, hdr)
}

func (h *Hub) openStream(ctx context.Context, nodeID string, hdr StreamHeader) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.RLock()
	ns, ok := h.sessions[nodeID]
	closed := h.closed
	h.mu.RUnlock()
	if closed {
		return nil, ErrHubClosed
	}
	if !ok || ns.session.IsClosed() {
		return nil, fmt.Errorf("%w: %s", ErrNodeNotConnected, nodeID)
	}

	raw, err := ns.session.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("open %s stream to %s: %w", hdr.Type, nodeID, err)
	}
	if err := WriteStreamHeader(raw, hdr); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("write %s header to %s: %w", hdr.Type, nodeID, err)
	}
	return h.trackStream(hdr.Type, raw), nil
}

func (h *Hub) authorizedSandboxIPs(ctx context.Context, nodeID, sandboxID string) ([]string, error) {
	if h.store == nil {
		return nil, nil
	}
	eps, _, err := store.ListTyped[model.NetworkEndpoint](ctx, h.store, model.KindNetworkEndpoint, store.ListFilter{
		NodeID: nodeID,
	})
	if err != nil {
		return nil, fmt.Errorf("lookup sandbox endpoints: %w", err)
	}
	var ips []string
	for _, ep := range eps {
		if ep.Spec.SandboxID == sandboxID && ep.Spec.NodeID == nodeID && ep.Spec.IP != "" {
			ips = append(ips, ep.Spec.IP)
		}
	}
	return ips, nil
}

// ConnectedNodes returns a sorted list of currently connected node IDs.
func (h *Hub) ConnectedNodes() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.sessions))
	for id, ns := range h.sessions {
		if !ns.session.IsClosed() {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// IsConnected reports whether nodeID currently has an active yamux session.
func (h *Hub) IsConnected(nodeID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	ns, ok := h.sessions[nodeID]
	return ok && !ns.session.IsClosed()
}

// Close terminates all active node sessions and waits for background goroutines.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	sessions := make([]*nodeSession, 0, len(h.sessions))
	for _, ns := range h.sessions {
		sessions = append(sessions, ns)
	}
	h.sessions = make(map[string]*nodeSession)
	h.updateConnectedMetricsLocked()
	h.mu.Unlock()

	for _, ns := range sessions {
		ns.cancel()
		_ = ns.session.Close()
	}
	h.wg.Wait()
	return nil
}

func (h *Hub) authenticateRequest(ctx context.Context, r *http.Request) (string, *model.NodeToken, error) {
	if h.tokenValidator != nil {
		return h.tokenValidator(ctx, r)
	}

	nodeID := strings.TrimSpace(r.Header.Get(HeaderNodeID))
	if nodeID == "" {
		nodeID = strings.TrimSpace(r.URL.Query().Get("node_id"))
	}

	// 1. Authorization: Bearer <node-token>
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(authHeader, "Bearer ") {
		plaintext := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if plaintext == "" {
			return "", nil, ErrUnauthorized
		}
		if h.store == nil {
			return "", nil, ErrUnauthorized
		}
		wantHash := HashToken(plaintext)
		tokens, _, err := store.ListTyped[model.NodeToken](ctx, h.store, model.KindNodeToken, store.ListFilter{})
		if err != nil {
			return "", nil, err
		}
		now := time.Now().UTC()
		for i := range tokens {
			tok := &tokens[i]
			if len(tok.TokenHash) != len(wantHash) {
				continue
			}
			if subtle.ConstantTimeCompare([]byte(tok.TokenHash), []byte(wantHash)) != 1 {
				continue
			}
			if !tok.ExpiresAt.IsZero() && now.After(tok.ExpiresAt) {
				return "", nil, fmt.Errorf("%w: token expired", ErrUnauthorized)
			}
			if tok.SingleUse {
				// Single-use enrollment tokens cannot be reused once claimed — enrolled workers
				// receive a durable per-node credential on RegisterNode.
				if tok.UsedByNodeID != "" {
					return "", nil, fmt.Errorf("%w: single-use token already used by %s", ErrUnauthorized, tok.UsedByNodeID)
				}
				if nodeID == "" {
					nodeID = store.NewNodeID()
				}
				claimed, err := h.claimSingleUseToken(ctx, tok.ID, nodeID)
				if err != nil {
					return "", nil, err
				}
				tok = claimed
			} else {
				if nodeID == "" {
					if tok.UsedByNodeID != "" {
						nodeID = tok.UsedByNodeID
					} else {
						nodeID = store.NewNodeID()
					}
				}
				if tok.UsedByNodeID != "" && tok.UsedByNodeID != nodeID {
					return "", nil, fmt.Errorf("%w: token bound to node %s", ErrUnauthorized, tok.UsedByNodeID)
				}
			}

			// Prevent node_id spoofing: reject displacing an active session that
			// authenticated with a different node-bound credential.
			h.mu.RLock()
			existingSess, hasExisting := h.sessions[nodeID]
			h.mu.RUnlock()
			if hasExisting && !existingSess.session.IsClosed() && existingSess.token != nil &&
				existingSess.token.ID != tok.ID && existingSess.token.UsedByNodeID == nodeID && tok.UsedByNodeID != nodeID {
				return "", nil, fmt.Errorf("%w: node %s is already authenticated with a dedicated credential", ErrUnauthorized, nodeID)
			}
			return nodeID, tok, nil
		}
		return "", nil, fmt.Errorf("%w: invalid bearer token", ErrUnauthorized)
	}

	// 2. Mutual TLS client certificate authentication.
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		cn := strings.TrimSpace(r.TLS.PeerCertificates[0].Subject.CommonName)
		if cn != "" {
			if nodeID == "" {
				nodeID = cn
			}
			if nodeID != cn {
				return "", nil, fmt.Errorf("%w: cert CN %q does not match node_id %q", ErrUnauthorized, cn, nodeID)
			}
			return nodeID, nil, nil
		}
	}

	return "", nil, fmt.Errorf("%w: missing credentials", ErrUnauthorized)
}

func (h *Hub) claimSingleUseToken(ctx context.Context, tokenID, nodeID string) (*model.NodeToken, error) {
	for attempt := 0; attempt < 5; attempt++ {
		var cur model.NodeToken
		if err := h.store.Get(ctx, model.KindNodeToken, tokenID, &cur); err != nil {
			return nil, fmt.Errorf("%w: token lookup failed: %v", ErrUnauthorized, err)
		}
		if cur.UsedByNodeID != "" {
			if cur.UsedByNodeID == nodeID {
				return &cur, nil
			}
			return nil, fmt.Errorf("%w: single-use token already used by %s", ErrUnauthorized, cur.UsedByNodeID)
		}
		_, err := h.store.UpdateSpec(ctx, model.KindNodeToken, tokenID, cur.ResourceVersion, func(raw json.RawMessage) (any, error) {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, err
			}
			if used, _ := m["used_by_node_id"].(string); used != "" && used != nodeID {
				return nil, fmt.Errorf("%w: single-use token already used by %s", ErrUnauthorized, used)
			}
			m["used_by_node_id"] = nodeID
			return m, nil
		})
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := h.store.Get(ctx, model.KindNodeToken, tokenID, &cur); err != nil {
			return nil, err
		}
		return &cur, nil
	}
	return nil, fmt.Errorf("%w: single-use token claim conflict", ErrUnauthorized)
}

func (h *Hub) trackStream(typ StreamType, conn net.Conn) net.Conn {
	if h.metrics == nil || h.metrics.NodeLinkStreamsActive == nil {
		return conn
	}
	g := h.metrics.NodeLinkStreamsActive.WithLabelValues(string(typ))
	g.Inc()
	return &trackedConn{
		Conn: conn,
		onClose: func() {
			g.Dec()
		},
	}
}

type trackedConn struct {
	net.Conn
	once    sync.Once
	onClose func()
}

func (t *trackedConn) Close() error {
	err := t.Conn.Close()
	t.once.Do(t.onClose)
	return err
}

func isNodeScopedKind(kind model.ObjectKind) bool {
	switch kind {
	case model.KindSandbox,
		model.KindVolume,
		model.KindVolumeAttachment,
		model.KindVolumeSnapshot,
		model.KindPortForward:
		return true
	default:
		return false
	}
}

func isEventRelevantToNode(ev model.WatchEvent, nodeID string, kindSet map[model.ObjectKind]struct{}) bool {
	if _, ok := kindSet[ev.Kind]; !ok {
		return false
	}
	if isNodeScopedKind(ev.Kind) {
		return ev.NodeID == nodeID
	}
	return true
}

func buildResponse(id string, payload any, code string, err error) ControlEnvelope {
	env := ControlEnvelope{
		ID:   id,
		Op:   OpResponse,
		Code: code,
	}
	if err != nil {
		env.Error = err.Error()
		return env
	}
	if payload != nil {
		if b, mErr := json.Marshal(payload); mErr == nil {
			env.Payload = b
		}
	}
	return env
}

func mapStoreErrorCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, store.ErrConflict):
		return "conflict"
	case errors.Is(err, store.ErrNotFound):
		return "not_found"
	case errors.Is(err, store.ErrAlreadyExists):
		return "already_exists"
	case errors.Is(err, ErrUnauthorized):
		return "unauthorized"
	default:
		return "internal"
	}
}
