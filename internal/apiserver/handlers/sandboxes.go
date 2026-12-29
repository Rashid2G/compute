package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListSandboxes handles GET /api/v1/sandboxes.
func (d *Deps) ListSandboxes(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Sandbox](r.Context(), d.Store, model.KindSandbox, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.SandboxList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateSandbox handles POST /api/v1/sandboxes.
func (d *Deps) CreateSandbox(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateSandboxRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if req.Spec.Runtime == "" {
		req.Spec.Runtime = model.RuntimeFirecracker
	}
	if req.Spec.DesiredState == "" {
		req.Spec.DesiredState = model.DesiredStateRunning
	}
	if d.Quotas != nil {
		if err := d.Quotas.CheckSandboxQuota(r.Context(), p.TenantID, req.Spec.Resources.Requests, TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
	}

	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewSandboxID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
			Finalizers:  []string{model.FinalizerSandboxCleanup},
		},
		Spec: req.Spec,
		Status: model.SandboxStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindSandbox, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "sandbox.create", model.KindSandbox, sbx.ID, "ok", map[string]any{"name": sbx.Name, "runtime": sbx.Spec.Runtime})
	WriteJSON(w, http.StatusCreated, sbx)
}

// BulkCreateSandboxes handles POST /api/v1/sandboxes/bulk.
func (d *Deps) BulkCreateSandboxes(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.BulkCreateSandboxesRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	prefix := strings.TrimSpace(req.NamePrefix)
	if prefix == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name_prefix is required", TraceID(r)))
		return
	}
	if req.Count < 1 || req.Count > 50 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "count must be between 1 and 50", TraceID(r)))
		return
	}
	if req.Spec.Runtime == "" {
		req.Spec.Runtime = model.RuntimeFirecracker
	}
	if req.Spec.DesiredState == "" {
		req.Spec.DesiredState = model.DesiredStateRunning
	}

	resp := api.BulkCreateSandboxesResponse{
		Created: make([]model.Sandbox, 0, req.Count),
	}
	traceID := TraceID(r)
	for i := 1; i <= req.Count; i++ {
		name := fmt.Sprintf("%s-%d", prefix, i)
		if d.Quotas != nil {
			if err := d.Quotas.CheckSandboxQuota(r.Context(), p.TenantID, req.Spec.Resources.Requests, traceID); err != nil {
				resp.Errors = append(resp.Errors, api.BulkItemError{Name: name, Error: err.Error()})
				continue
			}
		}
		sbx := model.Sandbox{
			ObjectMeta: model.ObjectMeta{
				ID:          store.NewSandboxID(),
				Name:        name,
				TenantID:    p.TenantID,
				Labels:      req.Labels,
				Annotations: req.Annotations,
				Finalizers:  []string{model.FinalizerSandboxCleanup},
			},
			Spec: req.Spec,
			Status: model.SandboxStatus{
				Phase: "Pending",
			},
		}
		if err := d.Store.Create(r.Context(), model.KindSandbox, &sbx); err != nil {
			resp.Errors = append(resp.Errors, api.BulkItemError{Name: name, Error: err.Error()})
			continue
		}
		resp.Created = append(resp.Created, sbx)
	}

	d.RecordAudit(r, "sandbox.bulk_create", model.KindSandbox, "", "ok", map[string]any{
		"name_prefix": prefix,
		"requested":   req.Count,
		"created":     len(resp.Created),
		"errors":      len(resp.Errors),
		"runtime":     req.Spec.Runtime,
	})
	status := http.StatusCreated
	if len(resp.Created) == 0 && len(resp.Errors) > 0 {
		status = http.StatusOK
	}
	WriteJSON(w, status, resp)
}

// BulkSandboxAction handles POST /api/v1/sandboxes/bulk-action.
func (d *Deps) BulkSandboxAction(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return
	}
	var req api.BulkSandboxActionRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "start", "stop", "pause", "resume", "hibernate", "delete":
	default:
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "action must be one of start, stop, pause, resume, hibernate, delete", TraceID(r)))
		return
	}
	if len(req.SandboxIDs) == 0 || len(req.SandboxIDs) > 100 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "sandbox_ids must contain between 1 and 100 IDs", TraceID(r)))
		return
	}

	resp := api.BulkSandboxActionResponse{
		Action:    action,
		Succeeded: make([]string, 0, len(req.SandboxIDs)),
	}
	ctx := r.Context()
	for _, rawID := range req.SandboxIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			resp.Errors = append(resp.Errors, api.BulkItemError{ID: rawID, Error: "sandbox id is empty"})
			continue
		}
		var sbx model.Sandbox
		if err := d.Store.Get(ctx, model.KindSandbox, id, &sbx); err != nil {
			resp.Errors = append(resp.Errors, api.BulkItemError{ID: id, Error: err.Error()})
			continue
		}
		if !p.IsAdmin() && (sbx.TenantID == "" || p.TenantID != sbx.TenantID) {
			resp.Errors = append(resp.Errors, api.BulkItemError{ID: id, Name: sbx.Name, Error: "access denied for tenant"})
			continue
		}

		var opErr error
		switch action {
		case "start", "resume":
			if sbx.Binding != nil && sbx.Binding.NodeID != "" && d.Scheduler != nil {
				opErr = d.Scheduler.Ledger().ReserveStart(ctx, id)
			} else {
				_, opErr = d.Store.UpdateSpec(ctx, model.KindSandbox, id, sbx.ResourceVersion, func(cur json.RawMessage) (any, error) {
					var spec model.SandboxSpec
					if err := json.Unmarshal(cur, &spec); err != nil {
						return nil, err
					}
					spec.DesiredState = model.DesiredStateRunning
					return spec, nil
				})
			}
		case "stop":
			_, opErr = d.Store.UpdateSpec(ctx, model.KindSandbox, id, sbx.ResourceVersion, func(cur json.RawMessage) (any, error) {
				var spec model.SandboxSpec
				if err := json.Unmarshal(cur, &spec); err != nil {
					return nil, err
				}
				spec.DesiredState = model.DesiredStateStopped
				return spec, nil
			})
		case "pause":
			_, opErr = d.Store.UpdateSpec(ctx, model.KindSandbox, id, sbx.ResourceVersion, func(cur json.RawMessage) (any, error) {
				var spec model.SandboxSpec
				if err := json.Unmarshal(cur, &spec); err != nil {
					return nil, err
				}
				spec.DesiredState = model.DesiredStateSuspended
				return spec, nil
			})
		case "hibernate":
			newRV, err := d.Store.UpdateMeta(ctx, model.KindSandbox, id, sbx.ResourceVersion, func(m *model.ObjectMeta) error {
				if m.Annotations == nil {
					m.Annotations = make(map[string]string)
				}
				m.Annotations["compute.io/suspend-mode"] = "hibernate"
				return nil
			})
			if err != nil {
				opErr = err
			} else {
				_, opErr = d.Store.UpdateSpec(ctx, model.KindSandbox, id, newRV, func(cur json.RawMessage) (any, error) {
					var spec model.SandboxSpec
					if err := json.Unmarshal(cur, &spec); err != nil {
						return nil, err
					}
					spec.DesiredState = model.DesiredStateSuspended
					return spec, nil
				})
			}
		case "delete":
			if sbx.Spec.Protected {
				opErr = fmt.Errorf("sandbox is protected from deletion")
			} else {
				_, _, opErr = d.requestSandboxDelete(ctx, &sbx)
			}
		}

		if opErr != nil {
			resp.Errors = append(resp.Errors, api.BulkItemError{ID: id, Name: sbx.Name, Error: opErr.Error()})
			continue
		}
		resp.Succeeded = append(resp.Succeeded, id)
	}

	d.RecordAudit(r, "sandbox.bulk_"+action, model.KindSandbox, "", "ok", map[string]any{
		"requested": len(req.SandboxIDs),
		"succeeded": len(resp.Succeeded),
		"errors":    len(resp.Errors),
	})
	WriteJSON(w, http.StatusOK, resp)
}

// GetSandbox handles GET /api/v1/sandboxes/{id}.
func (d *Deps) GetSandbox(w http.ResponseWriter, r *http.Request) {
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, r.PathValue("id"), &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, sbx)
}

// UpdateSandbox handles PATCH /api/v1/sandboxes/{id}.
func (d *Deps) UpdateSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req api.UpdateSandboxRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	rv := sbx.ResourceVersion
	if req.ResourceVersion != nil {
		rv = *req.ResourceVersion
	}
	if req.Labels != nil || req.Annotations != nil || req.Name != nil {
		newRV, err := d.Store.UpdateMeta(r.Context(), model.KindSandbox, id, rv, func(m *model.ObjectMeta) error {
			if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
				m.Name = strings.TrimSpace(*req.Name)
			}
			if req.Labels != nil {
				m.Labels = req.Labels
			}
			if req.Annotations != nil {
				m.Annotations = req.Annotations
			}
			return nil
		})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		rv = newRV
	}
	if req.Spec != nil {
		if _, err := d.Store.UpdateSpec(r.Context(), model.KindSandbox, id, rv, func(_ json.RawMessage) (any, error) {
			return *req.Spec, nil
		}); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	var updated model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &updated); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "sandbox.update", model.KindSandbox, id, "ok", nil)
	WriteJSON(w, http.StatusOK, updated)
}

// requestSandboxDelete strips FinalizerSandboxCleanup for unbound sandboxes
// (which have no nodeagent watching them) so DELETE immediately hard-deletes them
// instead of leaving them stuck in Terminating forever.
func (d *Deps) requestSandboxDelete(ctx context.Context, sbx *model.Sandbox) (bool, int64, error) {
	if (sbx.Binding == nil || sbx.Binding.NodeID == "") && sbx.HasFinalizer(model.FinalizerSandboxCleanup) {
		newRV, err := d.Store.UpdateMeta(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, func(m *model.ObjectMeta) error {
			m.RemoveFinalizer(model.FinalizerSandboxCleanup)
			return nil
		})
		if err != nil {
			return false, 0, err
		}
		sbx.RemoveFinalizer(model.FinalizerSandboxCleanup)
		sbx.ResourceVersion = newRV
	}
	return d.RequestDelete(ctx, model.KindSandbox, sbx.ID, &sbx.ObjectMeta)
}

// DeleteSandbox handles DELETE /api/v1/sandboxes/{id}.
func (d *Deps) DeleteSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	if sbx.Spec.Protected {
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "sandbox is protected from deletion", TraceID(r)))
		return
	}
	deleted, rv, err := d.requestSandboxDelete(r.Context(), &sbx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	action := "terminating"
	if deleted {
		action = "delete"
	}
	d.RecordAudit(r, "sandbox.delete", model.KindSandbox, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
}

// StartSandbox handles POST /api/v1/sandboxes/{id}/start.
// When bound to a node and a Scheduler is attached, it uses scheduler.Ledger().ReserveStart
// to atomically reserve compute capacity before transitioning DesiredState to Running.
func (d *Deps) StartSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}

	if sbx.Binding != nil && sbx.Binding.NodeID != "" && d.Scheduler != nil {
		if err := d.Scheduler.Ledger().ReserveStart(r.Context(), id); err != nil {
			WriteError(w, r, err)
			return
		}
	} else {
		if _, err := d.Store.UpdateSpec(r.Context(), model.KindSandbox, id, sbx.ResourceVersion, func(cur json.RawMessage) (any, error) {
			var spec model.SandboxSpec
			if err := json.Unmarshal(cur, &spec); err != nil {
				return nil, err
			}
			spec.DesiredState = model.DesiredStateRunning
			return spec, nil
		}); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	rv, _ := d.Store.LatestResourceVersion(r.Context())
	d.RecordAudit(r, "sandbox.start", model.KindSandbox, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "start", ResourceID: id, ResourceVersion: rv})
}

func (d *Deps) setSandboxDesiredState(w http.ResponseWriter, r *http.Request, action string, target model.DesiredState) {
	id := r.PathValue("id")
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	rv, err := d.Store.UpdateSpec(r.Context(), model.KindSandbox, id, sbx.ResourceVersion, func(cur json.RawMessage) (any, error) {
		var spec model.SandboxSpec
		if err := json.Unmarshal(cur, &spec); err != nil {
			return nil, err
		}
		spec.DesiredState = target
		return spec, nil
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "sandbox."+action, model.KindSandbox, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
}

// StopSandbox handles POST /api/v1/sandboxes/{id}/stop.
func (d *Deps) StopSandbox(w http.ResponseWriter, r *http.Request) {
	d.setSandboxDesiredState(w, r, "stop", model.DesiredStateStopped)
}

// PauseSandbox handles POST /api/v1/sandboxes/{id}/pause.
func (d *Deps) PauseSandbox(w http.ResponseWriter, r *http.Request) {
	d.setSandboxDesiredState(w, r, "pause", model.DesiredStateSuspended)
}

// ResumeSandbox handles POST /api/v1/sandboxes/{id}/resume.
func (d *Deps) ResumeSandbox(w http.ResponseWriter, r *http.Request) {
	d.StartSandbox(w, r)
}

// HibernateSandbox handles POST /api/v1/sandboxes/{id}/hibernate.
func (d *Deps) HibernateSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	if sbx.Spec.Runtime == model.RuntimePodman {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "runtime podman does not support hibernate", TraceID(r)))
		return
	}
	if sbx.Binding != nil && sbx.Binding.NodeID != "" {
		var node model.Node
		if err := d.Store.Get(r.Context(), model.KindNode, sbx.Binding.NodeID, &node); err == nil {
			for _, rc := range node.Status.Runtimes {
				if rc.Name == sbx.Spec.Runtime && !rc.SupportsHibernate {
					WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, fmt.Sprintf("runtime %s does not support hibernate", sbx.Spec.Runtime), TraceID(r)))
					return
				}
			}
		}
	}
	rv := sbx.ResourceVersion
	newRV, err := d.Store.UpdateMeta(r.Context(), model.KindSandbox, id, rv, func(m *model.ObjectMeta) error {
		if m.Annotations == nil {
			m.Annotations = make(map[string]string)
		}
		m.Annotations["compute.io/suspend-mode"] = "hibernate"
		return nil
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rv, err = d.Store.UpdateSpec(r.Context(), model.KindSandbox, id, newRV, func(cur json.RawMessage) (any, error) {
		var spec model.SandboxSpec
		if err := json.Unmarshal(cur, &spec); err != nil {
			return nil, err
		}
		spec.DesiredState = model.DesiredStateSuspended
		return spec, nil
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "sandbox.hibernate", model.KindSandbox, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "hibernate", ResourceID: id, ResourceVersion: rv})
}

// ExecSandbox handles POST /api/v1/sandboxes/{id}/exec over nodelink.Hub.OpenExec.
func (d *Deps) ExecSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	if sbx.Binding == nil || sbx.Binding.NodeID == "" {
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "sandbox is not bound to a node", TraceID(r)))
		return
	}
	if d.Hub == nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, "nodelink hub unavailable", TraceID(r)))
		return
	}

	var req api.ExecRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if len(req.Command) == 0 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "command is required", TraceID(r)))
		return
	}

	timeout := 60 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	start := time.Now()
	stream, err := d.Hub.OpenExec(ctx, sbx.Binding.NodeID, nodelink.StreamHeader{
		Type:      nodelink.StreamExec,
		SandboxID: sbx.ID,
		Command:   req.Command,
		Env:       req.Env,
		User:      req.User,
		WorkDir:   req.WorkDir,
		TTY:       req.TTY,
		Rows:      uint16(req.Rows),
		Cols:      uint16(req.Cols),
	})
	if err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, err.Error(), TraceID(r)))
		return
	}
	defer stream.Close()

	if len(req.Stdin) > 0 {
		if err := nodelink.WriteFrame(stream, nodelink.FrameStdin, req.Stdin); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	// Signal EOF on stdin with an empty FrameStdin.
	_ = nodelink.WriteFrame(stream, nodelink.FrameStdin, nil)

	var resp api.ExecResponse
	for {
		typ, payload, err := nodelink.ReadFrame(stream)
		if err != nil {
			if err == io.EOF {
				break
			}
			if ctx.Err() == context.DeadlineExceeded {
				resp.TimedOut = true
				break
			}
			WriteJSON(w, http.StatusBadGateway, api.NewAPIError(api.ErrCodeServiceUnavailable, err.Error(), TraceID(r)))
			return
		}
		switch typ {
		case nodelink.FrameStdout:
			resp.Stdout = append(resp.Stdout, payload...)
		case nodelink.FrameStderr:
			resp.Stderr = append(resp.Stderr, payload...)
		case nodelink.FrameExit:
			if code, decErr := nodelink.DecodeExitPayload(payload); decErr == nil {
				resp.ExitCode = int(code)
			}
			resp.DurationMs = time.Since(start).Milliseconds()
			WriteJSON(w, http.StatusOK, resp)
			return
		case nodelink.FrameError:
			WriteJSON(w, http.StatusBadGateway, api.NewAPIError(api.ErrCodeInternalError, string(payload), TraceID(r)))
			return
		}
	}
	resp.DurationMs = time.Since(start).Milliseconds()
	WriteJSON(w, http.StatusOK, resp)
}

// ConsoleSandbox handles GET /api/v1/sandboxes/{id}/console over WebSocket,
// bridging binary PTY frames and JSON resize messages with nodelink.Hub.OpenConsole.
func (d *Deps) ConsoleSandbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, id, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	if sbx.Binding == nil || sbx.Binding.NodeID == "" {
		WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "sandbox is not bound to a node", TraceID(r)))
		return
	}
	if d.Hub == nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, "nodelink hub unavailable", TraceID(r)))
		return
	}

	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	if rows <= 0 {
		rows = 24
	}
	if cols <= 0 {
		cols = 80
	}

	stream, err := d.Hub.OpenConsole(r.Context(), sbx.Binding.NodeID, nodelink.StreamHeader{
		Type:      nodelink.StreamConsole,
		SandboxID: sbx.ID,
		User:      r.URL.Query().Get("user"),
		TTY:       true,
		Rows:      uint16(rows),
		Cols:      uint16(cols),
	})
	if err != nil {
		WriteJSON(w, http.StatusServiceUnavailable, api.NewAPIError(api.ErrCodeServiceUnavailable, err.Error(), TraceID(r)))
		return
	}
	defer stream.Close()

	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// WebSocket -> nodelink console stream
	go func() {
		defer cancel()
		for {
			msgType, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if msgType == websocket.MessageText {
				var resize api.ConsoleResizeMessage
				if err := json.Unmarshal(data, &resize); err == nil && resize.Rows > 0 && resize.Cols > 0 {
					if err := nodelink.WriteResizeFrame(stream, uint16(resize.Rows), uint16(resize.Cols)); err != nil {
						return
					}
					continue
				}
			}
			if err := nodelink.WriteFrame(stream, nodelink.FrameStdin, data); err != nil {
				return
			}
		}
	}()

	// nodelink console stream -> WebSocket
	for {
		typ, payload, err := nodelink.ReadFrame(stream)
		if err != nil {
			return
		}
		switch typ {
		case nodelink.FrameStdout, nodelink.FrameStderr:
			if err := ws.Write(ctx, websocket.MessageBinary, payload); err != nil {
				return
			}
		case nodelink.FrameExit, nodelink.FrameError:
			return
		}
	}
}
