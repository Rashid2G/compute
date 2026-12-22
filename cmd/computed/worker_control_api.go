package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/master/auth"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

const (
	workerProvisionTimeout = 15 * time.Minute
	workerProbeTimeout     = 20 * time.Second
	workerShellOpenTimeout = 15 * time.Second
)

type activeProvisionTracker struct {
	mu      sync.Mutex
	byWork  map[string]string // workerID -> operationID
	logs    map[string][]string
	ops     map[string]*db.Operation
	maxLogs int
}

var serverProvisionTrackers sync.Map // *Server -> *activeProvisionTracker

func (s *Server) provisionTracker() *activeProvisionTracker {
	if v, ok := serverProvisionTrackers.Load(s); ok {
		return v.(*activeProvisionTracker)
	}
	t := &activeProvisionTracker{
		byWork:  make(map[string]string),
		logs:    make(map[string][]string),
		ops:     make(map[string]*db.Operation),
		maxLogs: 500,
	}
	actual, _ := serverProvisionTrackers.LoadOrStore(s, t)
	return actual.(*activeProvisionTracker)
}

func (t *activeProvisionTracker) tryAcquire(workerID, opID string, op *db.Operation) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if existing, ok := t.byWork[workerID]; ok && existing != "" {
		return existing, false
	}
	t.byWork[workerID] = opID
	if op != nil {
		stored := *op
		stored.Status = db.OperationStatusRunning
		t.ops[opID] = &stored
	} else {
		t.ops[opID] = nil
	}
	t.logs[opID] = nil
	return opID, true
}

func (t *activeProvisionTracker) release(workerID, opID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur, ok := t.byWork[workerID]; ok && cur == opID {
		delete(t.byWork, workerID)
	}
	logs := append([]string(nil), t.logs[opID]...)
	delete(t.logs, opID)
	delete(t.ops, opID)
	return logs
}

func (t *activeProvisionTracker) appendProgress(opID string, progress int, logLine string) (*db.Operation, []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if logLine != "" {
		lines := t.logs[opID]
		if len(lines) < t.maxLogs {
			t.logs[opID] = append(lines, logLine)
		}
	}
	op := t.ops[opID]
	if op != nil {
		if progress > op.Progress && progress < 100 {
			op.Progress = progress
		}
		opCopy := *op
		return &opCopy, append([]string(nil), t.logs[opID]...)
	}
	return nil, append([]string(nil), t.logs[opID]...)
}

func (s *Server) requireWorkerScope(w http.ResponseWriter, r *http.Request, scope string) bool {
	if !s.requireAdminAccess(w, r) {
		return false
	}
	if !s.authEnabled() {
		return true
	}
	authCtx := auth.GetAuth(r.Context())
	if authCtx == nil || authCtx.APIKey == nil || len(authCtx.Scopes) == 0 {
		// Session auth or unrestricted admin key.
		return true
	}
	for _, sc := range authCtx.Scopes {
		sc = strings.TrimSpace(sc)
		if sc == "*" || sc == "admin" || sc == "admin:*" || sc == "workers:*" || sc == scope {
			return true
		}
	}
	httpError(w, fmt.Sprintf("API key lacks required scope %q", scope), http.StatusForbidden)
	return false
}

func workerHasFeature(node *db.WorkerNode, feature string) bool {
	if node == nil {
		return false
	}
	raw := strings.TrimSpace(node.FeaturesJSON)
	if raw == "" || raw == "[]" {
		return false
	}
	var feats []string
	if err := json.Unmarshal([]byte(raw), &feats); err != nil {
		return false
	}
	for _, f := range feats {
		if strings.EqualFold(strings.TrimSpace(f), feature) {
			return true
		}
	}
	return false
}

func parseDesiredRuntimesList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool)
	for _, rt := range list {
		norm := strings.ToLower(strings.TrimSpace(rt))
		if norm == "" || norm == "auto" {
			continue
		}
		if norm == "fc" {
			norm = "firecracker"
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func parseAvailableRuntimesMap(node *db.WorkerNode) map[string]bool {
	avail := make(map[string]bool)
	if node == nil {
		return avail
	}
	if raw := strings.TrimSpace(node.RuntimesJSON); raw != "" && raw != "{}" {
		var rts map[string]api.RuntimeCapability
		if err := json.Unmarshal([]byte(raw), &rts); err == nil && len(rts) > 0 {
			for k, v := range rts {
				if v.Available {
					avail[strings.ToLower(strings.TrimSpace(k))] = true
				}
			}
			return avail
		}
	}
	if raw := strings.TrimSpace(node.CapabilitiesJSON); raw != "" && raw != "{}" {
		var caps struct {
			Runtimes    map[string]api.RuntimeCapability `json:"runtimes"`
			Firecracker *bool                            `json:"firecracker"`
			QEMU        *bool                            `json:"qemu"`
			Podman      *bool                            `json:"podman"`
		}
		if err := json.Unmarshal([]byte(raw), &caps); err == nil {
			if len(caps.Runtimes) > 0 {
				for k, v := range caps.Runtimes {
					if v.Available {
						avail[strings.ToLower(strings.TrimSpace(k))] = true
					}
				}
				return avail
			}
			if caps.Firecracker != nil && *caps.Firecracker {
				avail["firecracker"] = true
			}
			if caps.QEMU != nil && *caps.QEMU {
				avail["qemu"] = true
			}
			if caps.Podman != nil && *caps.Podman {
				avail["podman"] = true
			}
		}
	}
	return avail
}

// resolveWorkerDesiredProfile resolves desired runtimes and auto_provision from the
// node first, falling back to its worker pool policy_json when the node does not
// specify its own desired runtimes.
func (s *Server) resolveWorkerDesiredProfile(ctx context.Context, node *db.WorkerNode) (desired []string, autoProvision bool) {
	if node == nil {
		return nil, false
	}
	desired = parseDesiredRuntimesList(node.DesiredRuntimesJSON)
	autoProvision = node.AutoProvision

	if st := s.getStore(); st != nil && strings.TrimSpace(node.PoolID) != "" {
		if pool, err := st.GetWorkerPool(ctx, node.PoolID); err == nil && pool != nil {
			rawPolicy := strings.TrimSpace(pool.PolicyJSON)
			if rawPolicy != "" && rawPolicy != "{}" {
				var pol struct {
					DesiredRuntimes []string `json:"desired_runtimes"`
					AutoProvision   bool     `json:"auto_provision"`
				}
				if json.Unmarshal([]byte(rawPolicy), &pol) == nil {
					if len(desired) == 0 && len(pol.DesiredRuntimes) > 0 {
						b, _ := json.Marshal(pol.DesiredRuntimes)
						desired = parseDesiredRuntimesList(string(b))
					}
					if !autoProvision && pol.AutoProvision {
						autoProvision = true
					}
				}
			}
		}
	}
	return desired, autoProvision
}

func (s *Server) applyWorkerCapabilitiesUpdate(
	ctx context.Context,
	workerID string,
	caps map[string]interface{},
	runtimes map[string]api.RuntimeCapability,
	features []string,
) error {
	st := s.getStore()
	if st == nil {
		return nil
	}
	node, err := st.GetWorkerNode(ctx, workerID)
	if err != nil || node == nil {
		return err
	}

	mergedCaps := make(map[string]interface{})
	if strings.TrimSpace(node.CapabilitiesJSON) != "" && node.CapabilitiesJSON != "{}" {
		_ = json.Unmarshal([]byte(node.CapabilitiesJSON), &mergedCaps)
	}
	for k, v := range caps {
		mergedCaps[k] = v
	}
	if len(runtimes) > 0 {
		mergedCaps["runtimes"] = runtimes
		if b, err := json.Marshal(runtimes); err == nil {
			node.RuntimesJSON = string(b)
		}
		if fc, ok := runtimes["firecracker"]; ok && strings.TrimSpace(fc.Version) != "" {
			node.FCVersion = strings.TrimSpace(fc.Version)
		}
	}
	if len(features) > 0 {
		mergedCaps["features"] = features
		if b, err := json.Marshal(features); err == nil {
			node.FeaturesJSON = string(b)
		}
	}
	if b, err := json.Marshal(mergedCaps); err == nil {
		node.CapabilitiesJSON = string(b)
	}
	now := time.Now().UTC()
	node.LastHeartbeat = &now
	if err := st.SaveWorkerNode(ctx, node); err != nil {
		return err
	}
	if s.workers != nil {
		if rw, ok := s.workers.Get(node.ID); ok && rw != nil {
			_, _, _, _, metrics := rw.SnapshotState()
			rw.UpdateHeartbeatState(mergedCaps, metrics, "")
		}
	}
	s.broadcastClusterUpdate()
	return nil
}

// handleWorkerShell upgrades GET /api/v1/workers/{id}/shell to a bidirectional
// WebSocket PTY stream connected to the worker host.
func (s *Server) handleWorkerShell(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWorkerScope(w, r, "workers:ssh") {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	node, err := st.GetWorkerNode(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}
	if node.ID == "nod_host_local" {
		httpError(w, "remote host shell is only available for enrolled worker nodes", http.StatusBadRequest)
		return
	}
	if s.workers == nil {
		httpError(w, "worker registry unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, connected := s.workers.Get(node.ID); !connected {
		s.recordEvent("worker.shell_rejected", getActor(r), node.ID, "rejected", 0, map[string]interface{}{
			"reason": "worker_offline",
		})
		httpError(w, "worker is offline", http.StatusConflict)
		return
	}
	if strings.TrimSpace(node.FeaturesJSON) != "" && node.FeaturesJSON != "[]" && !workerHasFeature(node, "host_shell") {
		s.recordEvent("worker.shell_rejected", getActor(r), node.ID, "rejected", 0, map[string]interface{}{
			"reason": "host_shell_disabled",
		})
		httpError(w, "worker does not allow host shell access (check --host-control policy)", http.StatusForbidden)
		return
	}

	cmdStr := r.URL.Query().Get("cmd")
	hasCmd := strings.TrimSpace(cmdStr) != ""
	exitEvent := hasCmd || r.URL.Query().Get("exit_event") == "1" || strings.EqualFold(r.URL.Query().Get("exit_event"), "true")

	opts := scheduler.WorkerShellOptions{
		Shell: strings.TrimSpace(r.URL.Query().Get("shell")),
		Rows:  parseConsoleDimension(r.URL.Query().Get("rows"), defaultConsoleRows),
		Cols:  parseConsoleDimension(r.URL.Query().Get("cols"), defaultConsoleCols),
	}
	if termVal := strings.TrimSpace(r.URL.Query().Get("term")); termVal != "" {
		opts.Env = map[string]string{"TERM": termVal}
	}

	openCtx, cancelOpen := context.WithTimeout(r.Context(), workerShellOpenTimeout)
	session, err := s.workers.OpenShell(openCtx, node.ID, opts)
	cancelOpen()
	if err != nil {
		s.recordEvent("worker.shell_rejected", getActor(r), node.ID, "rejected", 0, map[string]interface{}{
			"reason": err.Error(),
		})
		httpError(w, "failed to open worker host shell: "+err.Error(), http.StatusBadGateway)
		return
	}

	wsOpts, ok := s.checkWebSocketOrigin(w, r)
	if !ok {
		_ = session.Close()
		return
	}
	wsConn, err := websocket.Accept(w, r, wsOpts)
	if err != nil {
		_ = session.Close()
		return
	}
	wsConn.SetReadLimit(1 << 20)

	startTime := time.Now()
	actor := getActor(r)
	s.recordEvent("worker.shell_open", actor, node.ID, "connected", 0, map[string]interface{}{
		"worker_id":   node.ID,
		"worker_name": node.Name,
		"rows":        opts.Rows,
		"cols":        opts.Cols,
		"has_command": hasCmd,
		"remote_addr": r.RemoteAddr,
	})

	var startMarker []byte
	if hasCmd {
		token := uuid.NewString()
		startMarker = []byte("__COMPUTE_CMD_START_" + token + "__")
		execShell := opts.Shell
		if execShell == "" {
			execShell = "/bin/sh"
		}
		// Split the marker literal across printf arguments so PTY echo never matches it.
		initCmd := fmt.Sprintf("stty -echo -onlcr 2>/dev/null; printf '%%s%%s\\n' '__COMPUTE_CMD_START_' '%s__'; exec %s -c %s\n",
			token, shellQuote(execShell), shellQuote(cmdStr))
		if _, wErr := session.Write([]byte(initCmd)); wErr != nil {
			_ = session.Close()
			_ = wsConn.Close(websocket.StatusInternalError, "failed to launch command")
			return
		}
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer func() {
		_ = session.Close()
		_ = wsConn.Close(websocket.StatusNormalClosure, "session closed")
		s.recordEvent("worker.shell_closed", actor, node.ID, "delivered", int(time.Since(startTime).Milliseconds()), map[string]interface{}{
			"worker_id": node.ID,
			"exit_code": session.ExitCode(),
		})
	}()

	wsErrCh := make(chan error, 1)
	ptyErrCh := make(chan error, 1)

	// WebSocket -> Worker PTY
	go func() {
		for {
			msgType, data, rErr := wsConn.Read(ctx)
			if rErr != nil {
				wsErrCh <- rErr
				return
			}
			if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
				var ctrl struct {
					Type string `json:"type"`
					Rows uint16 `json:"rows"`
					Cols uint16 `json:"cols"`
				}
				if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" && ctrl.Rows > 0 && ctrl.Cols > 0 {
					_ = session.Resize(ctrl.Rows, ctrl.Cols)
					continue
				}
			}
			if len(data) > 0 {
				if _, wErr := session.Write(data); wErr != nil {
					wsErrCh <- wErr
					return
				}
			}
		}
	}()

	// Worker PTY -> WebSocket
	go func() {
		buf := make([]byte, 32*1024)
		markerSeen := !hasCmd
		var preBuf []byte
		for {
			n, rErr := session.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if !markerSeen {
					preBuf = append(preBuf, chunk...)
					if idx := bytes.Index(preBuf, startMarker); idx >= 0 {
						after := preBuf[idx+len(startMarker):]
						// Consume the trailing line ending (\r\n or \n) after the marker.
						if bytes.HasPrefix(after, []byte("\r\n")) {
							after = after[2:]
							markerSeen = true
						} else if bytes.HasPrefix(after, []byte("\n")) {
							after = after[1:]
							markerSeen = true
						}
						if markerSeen {
							chunk = after
							preBuf = nil
						} else {
							chunk = nil
						}
					} else {
						chunk = nil
					}
				}
				if len(chunk) > 0 {
					if wErr := wsConn.Write(ctx, websocket.MessageBinary, chunk); wErr != nil {
						ptyErrCh <- wErr
						return
					}
				}
			}
			if rErr != nil {
				if !markerSeen && len(preBuf) > 0 {
					_ = wsConn.Write(ctx, websocket.MessageBinary, preBuf)
				}
				ptyErrCh <- rErr
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
	case <-wsErrCh:
	case <-ptyErrCh:
		if exitEvent {
			exitPayload, _ := json.Marshal(map[string]interface{}{
				"type":      "exit",
				"exit_code": session.ExitCode(),
			})
			_ = wsConn.Write(ctx, websocket.MessageText, exitPayload)
		}
	}
}

// handleWorkerProbe handles POST /api/v1/workers/{id}/probe.
func (s *Server) handleWorkerProbe(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWorkerScope(w, r, "workers:provision") {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	node, err := st.GetWorkerNode(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}
	if s.workers == nil {
		httpError(w, "worker registry unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, connected := s.workers.Get(node.ID); !connected {
		httpError(w, "worker is offline", http.StatusConflict)
		return
	}

	probeCtx, cancel := context.WithTimeout(r.Context(), workerProbeTimeout)
	defer cancel()

	var result api.WorkerHostProbeResult
	if err := s.workers.CallRPC(probeCtx, node.ID, "host.probe", nil, &result); err != nil {
		httpError(w, "worker probe failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	if result.WorkerID == "" {
		result.WorkerID = node.ID
	}

	_ = s.applyWorkerCapabilitiesUpdate(r.Context(), node.ID, result.Capabilities, result.Runtimes, result.Features)
	s.recordEvent("worker.probed", getActor(r), node.ID, "delivered", 0, map[string]interface{}{
		"worker_id":         node.ID,
		"host_control_mode": result.HostControlMode,
		"distro":            result.Distro,
		"package_manager":   result.PackageManager,
		"doctor_ok":         result.DoctorOK,
	})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// handleWorkerProvision handles POST /api/v1/workers/{id}/provision.
func (s *Server) handleWorkerProvision(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWorkerScope(w, r, "workers:provision") {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	node, err := st.GetWorkerNode(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}
	if s.workers == nil {
		httpError(w, "worker registry unavailable", http.StatusServiceUnavailable)
		return
	}
	if _, connected := s.workers.Get(node.ID); !connected {
		httpError(w, "worker is offline", http.StatusConflict)
		return
	}
	if strings.TrimSpace(node.FeaturesJSON) != "" && node.FeaturesJSON != "[]" && !workerHasFeature(node, "host_provision") {
		httpError(w, "worker does not allow host provisioning (check --host-control policy)", http.StatusForbidden)
		return
	}

	var req api.WorkerProvisionAPIRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpError(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	components, err := worker.NormalizeProvisionComponents(req.Components, req.InstallBaseImages)
	if err != nil {
		httpError(w, err.Error(), http.StatusBadRequest)
		return
	}

	ownerID, _ := s.currentOwnerID(r)
	resp, existingOp, err := s.startWorkerProvision(r.Context(), node, getActor(r), ownerID, api.WorkerProvisionRequest{
		Components:        components,
		InstallBaseImages: req.InstallBaseImages,
		ImageMode:         req.ImageMode,
	})
	if err != nil {
		if existingOp != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error":        err.Error(),
				"operation_id": existingOp,
			})
			return
		}
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) startWorkerProvision(
	ctx context.Context,
	node *db.WorkerNode,
	actor string,
	ownerID string,
	req api.WorkerProvisionRequest,
) (api.WorkerProvisionAPIResponse, string, error) {
	components, err := worker.NormalizeProvisionComponents(req.Components, req.InstallBaseImages)
	if err != nil {
		return api.WorkerProvisionAPIResponse{}, "", err
	}
	req.Components = components

	op, err := s.createOperation(ctx, operationSpec{
		OwnerID:    ownerID,
		Kind:       "worker.provision",
		TargetID:   node.ID,
		TargetName: node.Name,
		Actor:      actor,
		Request: map[string]interface{}{
			"worker_id":           node.ID,
			"components":          components,
			"install_base_images": req.InstallBaseImages,
			"image_mode":          req.ImageMode,
		},
	})
	if err != nil {
		return api.WorkerProvisionAPIResponse{}, "", err
	}

	tracker := s.provisionTracker()
	if existingOpID, acquired := tracker.tryAcquire(node.ID, op.ID, op); !acquired {
		s.finishOperation(ctx, op, nil, fmt.Errorf("provisioning already in progress (%s)", existingOpID))
		return api.WorkerProvisionAPIResponse{}, existingOpID, fmt.Errorf("provisioning already in progress for worker %s", node.ID)
	}

	opID := op.ID
	initialStatus := op.Status
	req.OperationID = opID
	go s.runWorkerProvisionAsync(node.ID, op, req)

	return api.WorkerProvisionAPIResponse{
		OperationID: opID,
		WorkerID:    node.ID,
		Status:      initialStatus,
		Components:  components,
	}, "", nil
}

func (s *Server) runWorkerProvisionAsync(workerID string, op *db.Operation, req api.WorkerProvisionRequest) {
	tracker := s.provisionTracker()
	bgCtx, cancel := context.WithTimeout(context.Background(), workerProvisionTimeout)
	defer cancel()

	s.startOperation(bgCtx, op)

	var result api.WorkerProvisionResult
	rpcErr := s.workers.CallRPC(bgCtx, workerID, "host.provision", req, &result)

	streamedLogs := tracker.release(workerID, op.ID)
	if len(result.Logs) == 0 && len(streamedLogs) > 0 {
		result.Logs = streamedLogs
	}
	if len(result.Capabilities) > 0 || len(result.Runtimes) > 0 || len(result.Features) > 0 {
		_ = s.applyWorkerCapabilitiesUpdate(context.Background(), workerID, result.Capabilities, result.Runtimes, result.Features)
	}

	if rpcErr != nil {
		if len(result.Components) > 0 || len(result.Logs) > 0 {
			op.ResultJSON = marshalOperationPayload(result)
		}
		s.finishOperation(context.Background(), op, nil, rpcErr)
		return
	}
	s.finishOperation(context.Background(), op, result, nil)
}

func (s *Server) handleWorkerProvisionProgressFrame(workerID string, raw json.RawMessage) {
	var frame api.WorkerProvisionProgress
	if err := json.Unmarshal(raw, &frame); err != nil || strings.TrimSpace(frame.OperationID) == "" {
		return
	}
	tracker := s.provisionTracker()
	op, logs := tracker.appendProgress(frame.OperationID, frame.Progress, frame.LogLine)
	if op != nil {
		op.UpdatedAt = time.Now().UTC()
		op.ResultJSON = marshalOperationPayload(map[string]interface{}{
			"worker_id": workerID,
			"component": frame.Component,
			"step":      frame.Step,
			"status":    frame.Status,
			"logs":      logs,
		})
		if st := s.operationStore(); st != nil {
			_ = st.SaveOperation(context.Background(), op)
		}
	}
}

// handleWorkerProvisionsList handles GET /api/v1/workers/{id}/provisions.
func (s *Server) handleWorkerProvisionsList(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireAdminAccess(w, r) {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	node, err := st.GetWorkerNode(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}
	ops, err := st.ListOperations(r.Context(), db.OperationFilter{
		AllOwners: true,
		Kind:      "worker.provision",
		Limit:     100,
	})
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	filtered := make([]*db.Operation, 0)
	for _, op := range ops {
		if op != nil && op.Kind == "worker.provision" && (op.TargetID == node.ID || op.TargetName == node.Name) {
			filtered = append(filtered, op)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(filtered)
}

// handleWorkerProfile handles PUT/PATCH /api/v1/workers/{id}/profile.
func (s *Server) handleWorkerProfile(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWorkerScope(w, r, "workers:provision") {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	node, err := st.GetWorkerNode(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}

	var req api.WorkerProfileUpdateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		httpError(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}

	var cleanRuntimes []string
	if len(req.DesiredRuntimes) > 0 {
		seen := make(map[string]bool)
		for _, rt := range req.DesiredRuntimes {
			norm := strings.ToLower(strings.TrimSpace(rt))
			if norm == "" || norm == "auto" {
				continue
			}
			if norm == "fc" {
				norm = "firecracker"
			}
			switch norm {
			case "firecracker", "qemu", "podman":
			default:
				httpError(w, fmt.Sprintf("invalid desired runtime %q (expected firecracker, qemu, or podman)", rt), http.StatusBadRequest)
				return
			}
			if !seen[norm] {
				seen[norm] = true
				cleanRuntimes = append(cleanRuntimes, norm)
			}
		}
	}
	sort.Strings(cleanRuntimes)
	desiredJSON := "[]"
	if len(cleanRuntimes) > 0 {
		if b, err := json.Marshal(cleanRuntimes); err == nil {
			desiredJSON = string(b)
		}
	}

	autoProv := node.AutoProvision
	if req.AutoProvision != nil {
		autoProv = *req.AutoProvision
	}

	if err := st.UpdateWorkerNodeProfile(r.Context(), node.ID, desiredJSON, autoProv); err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.broadcastClusterUpdate()
	s.recordEvent("worker.profile_updated", getActor(r), node.ID, "delivered", 0, map[string]interface{}{
		"worker_id":        node.ID,
		"desired_runtimes": cleanRuntimes,
		"auto_provision":   autoProv,
	})

	ownerID, _ := s.currentOwnerID(r)
	var convergeResp *api.WorkerConvergeResponse
	if req.ConvergeNow || autoProv {
		res := s.convergeWorker(r.Context(), node.ID, getActor(r), ownerID, req.ConvergeNow)
		convergeResp = &res
	}

	updated, _ := st.GetWorkerNode(r.Context(), node.ID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"worker":   updated,
		"converge": convergeResp,
	})
}

// handleWorkerConverge handles POST /api/v1/workers/{id}/converge.
func (s *Server) handleWorkerConverge(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWorkerScope(w, r, "workers:provision") {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	node, err := st.GetWorkerNode(r.Context(), id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}

	ownerID, _ := s.currentOwnerID(r)
	res := s.convergeWorker(r.Context(), node.ID, getActor(r), ownerID, true)
	w.Header().Set("Content-Type", "application/json")
	if res.Status == "provisioning" {
		w.WriteHeader(http.StatusAccepted)
	}
	_ = json.NewEncoder(w).Encode(res)
}

// convergeWorker compares a worker's desired runtimes against its reported available
// runtimes and, when force or auto_provision is true, starts provisioning the missing ones.
func (s *Server) convergeWorker(ctx context.Context, workerID, actor, ownerID string, force bool) api.WorkerConvergeResponse {
	res := api.WorkerConvergeResponse{
		WorkerID: workerID,
		Status:   "skipped",
	}
	st := s.getStore()
	if st == nil {
		res.Message = "store unavailable"
		return res
	}
	node, err := st.GetWorkerNode(ctx, workerID)
	if err != nil || node == nil {
		res.Message = "worker not found"
		return res
	}
	res.WorkerID = node.ID

	desired, autoProv := s.resolveWorkerDesiredProfile(ctx, node)
	res.DesiredRuntimes = desired
	if len(desired) == 0 {
		res.Status = "converged"
		res.Message = "no desired runtimes configured"
		return res
	}

	avail := parseAvailableRuntimesMap(node)
	var missing []string
	for _, rt := range desired {
		if !avail[rt] {
			missing = append(missing, rt)
		}
	}
	res.Missing = missing
	if len(missing) == 0 {
		res.Status = "converged"
		res.Message = "all desired runtimes are available"
		return res
	}

	if !force && !autoProv {
		res.Status = "missing_components"
		res.Message = "auto_provision is disabled; run converge or provision manually"
		return res
	}
	if s.workers == nil {
		res.Status = "skipped"
		res.Message = "worker registry unavailable"
		return res
	}
	if _, connected := s.workers.Get(node.ID); !connected {
		res.Status = "skipped"
		res.Message = "worker is offline"
		return res
	}
	if strings.TrimSpace(node.FeaturesJSON) != "" && node.FeaturesJSON != "[]" && !workerHasFeature(node, "host_provision") {
		res.Status = "skipped"
		res.Message = "worker does not advertise host_provision capability"
		return res
	}

	installImages := false
	for _, m := range missing {
		if m == worker.ComponentFirecracker {
			installImages = true
			break
		}
	}

	provResp, existingOp, err := s.startWorkerProvision(ctx, node, actor, ownerID, api.WorkerProvisionRequest{
		Components:        missing,
		InstallBaseImages: installImages,
	})
	if err != nil {
		if existingOp != "" {
			res.Status = "provisioning"
			res.OperationID = existingOp
			res.Message = "provisioning already in progress"
			return res
		}
		res.Status = "skipped"
		res.Message = err.Error()
		return res
	}

	res.Status = "provisioning"
	res.OperationID = provResp.OperationID
	res.Message = fmt.Sprintf("provisioning missing runtimes: %s", strings.Join(missing, ", "))
	return res
}

func extractWorkerHomeDir(node *db.WorkerNode) string {
	if node != nil && strings.TrimSpace(node.CapabilitiesJSON) != "" && node.CapabilitiesJSON != "{}" {
		var caps map[string]interface{}
		if json.Unmarshal([]byte(node.CapabilitiesJSON), &caps) == nil {
			if raw, ok := caps["home_dir"].(string); ok && strings.TrimSpace(raw) != "" {
				return strings.TrimSpace(raw)
			}
		}
	}
	return worker.DefaultWorkerHome
}

// handleWorkerDecommission handles POST /api/v1/workers/{id}/decommission.
// It provides coordinated two-sided rollback: optionally tells a connected
// worker to uninstall its unified home directory, revokes its credentials and
// disconnects its WebSocket, and optionally removes the control-plane record.
func (s *Server) handleWorkerDecommission(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireWorkerScope(w, r, "workers:provision") {
		return
	}
	st := s.getStore()
	if st == nil {
		httpError(w, "store not available", http.StatusInternalServerError)
		return
	}
	ctx := r.Context()
	node, err := st.GetWorkerNode(ctx, id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if node == nil {
		httpError(w, "worker not found", http.StatusNotFound)
		return
	}
	if node.ID == "nod_host_local" {
		httpError(w, "cannot decommission the local control-plane host node", http.StatusBadRequest)
		return
	}

	var req api.WorkerDecommissionRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && err != io.EOF {
			httpError(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}
	}

	homeDir := extractWorkerHomeDir(node)
	localCmd := fmt.Sprintf("sudo %s/bin/compute-worker uninstall --home %s --yes", homeDir, shellQuote(homeDir))
	if req.KeepData {
		localCmd += " --keep-data"
	}

	resp := api.WorkerDecommissionResponse{
		WorkerID:             node.ID,
		Status:               "revoked",
		LocalRollbackCommand: localCmd,
	}

	// 1. Optional remote host uninstall while control channel is still alive.
	if req.UninstallHost {
		if s.workers != nil {
			if _, connected := s.workers.Get(node.ID); connected {
				if strings.TrimSpace(node.FeaturesJSON) != "" && node.FeaturesJSON != "[]" && !workerHasFeature(node, "host_uninstall") {
					resp.HostError = "worker does not allow remote uninstall (check --host-control policy)"
				} else {
					uCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					var uRes api.WorkerHostUninstallResult
					if rpcErr := s.workers.CallRPC(uCtx, node.ID, "host.uninstall", api.WorkerHostUninstallRequest{
						KeepData: req.KeepData,
					}, &uRes); rpcErr != nil {
						resp.HostError = rpcErr.Error()
					} else if uRes.Accepted {
						resp.HostUninstalled = true
					}
					cancel()
				}
			} else {
				resp.HostError = "worker is offline; run local_rollback_command on the host"
			}
		} else {
			resp.HostError = "worker registry unavailable"
		}
	}

	// 2. Always revoke credentials and disconnect the active WebSocket.
	_ = st.RevokeWorkerNode(ctx, node.ID)
	if s.workers != nil {
		if rw, connected := s.workers.Get(node.ID); connected && rw != nil {
			rw.WithStatusLock(func() {
				rw.SetStatus("revoked")
			})
			sendCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_ = s.workers.Send(sendCtx, node.ID, api.WorkerMessage{
				Version:  2,
				Type:     "worker.revoked",
				ID:       "revoke-" + node.ID,
				WorkerID: node.ID,
			})
			cancel()
		}
		s.workers.Disconnect(node.ID, "worker decommissioned")
	}

	// 3. Optionally remove the worker record from the control plane DB.
	if req.RemoveRecord {
		if err := st.DeleteWorkerNode(ctx, node.ID); err != nil {
			httpError(w, "worker revoked but failed to remove record: "+err.Error(), http.StatusInternalServerError)
			return
		}
		resp.RecordRemoved = true
		resp.Status = "decommissioned"
	}

	s.recordEvent("worker.decommissioned", getActor(r), node.ID, "delivered", 15, map[string]interface{}{
		"worker_id":        node.ID,
		"uninstall_host":   req.UninstallHost,
		"host_uninstalled": resp.HostUninstalled,
		"record_removed":   resp.RecordRemoved,
	})
	s.broadcastClusterUpdate()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
