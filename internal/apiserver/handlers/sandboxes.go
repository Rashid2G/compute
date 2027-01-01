package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

const maxExecOutputBytes = 4 << 20 // 4 MiB cap per stream (stdout/stderr)

func validateMountPath(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
		return fmt.Errorf("mount_path %q must be an absolute path", raw)
	}
	if strings.Contains(trimmed, "..") || strings.ContainsRune(trimmed, '\x00') {
		return fmt.Errorf("mount_path %q contains disallowed path segments", raw)
	}
	if path.Clean(trimmed) == "/" {
		return fmt.Errorf("mount_path cannot be root /")
	}
	return nil
}

// validateResourceRequirements rejects negative resources and Requests > Limits.
func validateResourceRequirements(res model.ResourceRequirements, traceID string) error {
	if res.Requests.HasNegative() || res.Limits.HasNegative() {
		return api.NewAPIError(api.ErrCodeBadRequest, "resource requests and limits must be non-negative", traceID)
	}
	checkPair := func(name string, req, lim int64) error {
		if lim > 0 && req > lim {
			return api.NewAPIError(api.ErrCodeBadRequest, fmt.Sprintf("resource request %s (%d) exceeds limit (%d)", name, req, lim), traceID)
		}
		return nil
	}
	if err := checkPair("milli_vcpu", res.Requests.MilliVCPU, res.Limits.MilliVCPU); err != nil {
		return err
	}
	if err := checkPair("memory_mb", res.Requests.MemoryMB, res.Limits.MemoryMB); err != nil {
		return err
	}
	if err := checkPair("disk_mb", res.Requests.DiskMB, res.Limits.DiskMB); err != nil {
		return err
	}
	if err := checkPair("gpus", res.Requests.GPUs, res.Limits.GPUs); err != nil {
		return err
	}
	return nil
}

// validateSandboxSpec validates resource bounds, cross-tenant Volume/Network/Artifact
// references (IDOR prevention), RWO volume exclusion, and non-admin placement restrictions.
func (d *Deps) validateSandboxSpec(ctx context.Context, p *Principal, spec *model.SandboxSpec, excludeSandboxID, traceID string) error {
	if p == nil {
		return api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", traceID)
	}
	if err := validateResourceRequirements(spec.Resources, traceID); err != nil {
		return err
	}
	if !p.IsAdmin() {
		if strings.TrimSpace(spec.Placement.NodeID) != "" {
			return api.NewAPIError(api.ErrCodePermissionDenied, "admin role required to pin placement.node_id", traceID)
		}
		if len(spec.Placement.Tolerations) > 0 {
			return api.NewAPIError(api.ErrCodePermissionDenied, "admin role required to specify placement.tolerations", traceID)
		}
	}

	// Validate cross-tenant Network references.
	for _, nref := range spec.Networks {
		netID := strings.TrimSpace(nref.NetworkID)
		if netID == "" {
			return api.NewAPIError(api.ErrCodeBadRequest, "spec.networks[].network_id is required", traceID)
		}
		var nw model.Network
		if err := d.Store.Get(ctx, model.KindNetwork, netID, &nw); err != nil {
			return err
		}
		if !p.IsAdmin() && nw.TenantID != p.TenantID {
			return api.NewAPIError(api.ErrCodePermissionDenied, "access denied for network "+netID, traceID)
		}
	}

	// Validate cross-tenant Volume references, mount paths, and RWO exclusion.
	if len(spec.Volumes) > 0 {
		allSandboxes, _, err := store.ListTyped[model.Sandbox](ctx, d.Store, model.KindSandbox, store.ListFilter{})
		if err != nil {
			return err
		}
		allAtts, _, err := store.ListTyped[model.VolumeAttachment](ctx, d.Store, model.KindVolumeAttachment, store.ListFilter{})
		if err != nil {
			return err
		}
		seenVols := make(map[string]struct{}, len(spec.Volumes))
		for _, vref := range spec.Volumes {
			volID := strings.TrimSpace(vref.VolumeID)
			if volID == "" {
				return api.NewAPIError(api.ErrCodeBadRequest, "spec.volumes[].volume_id is required", traceID)
			}
			if _, dup := seenVols[volID]; dup {
				return api.NewAPIError(api.ErrCodeBadRequest, "duplicate volume_id "+volID+" in spec.volumes", traceID)
			}
			seenVols[volID] = struct{}{}
			if err := validateMountPath(vref.MountPath); err != nil {
				return api.NewAPIError(api.ErrCodeBadRequest, err.Error(), traceID)
			}
			var vol model.Volume
			if err := d.Store.Get(ctx, model.KindVolume, volID, &vol); err != nil {
				return err
			}
			if !p.IsAdmin() && vol.TenantID != p.TenantID {
				return api.NewAPIError(api.ErrCodePermissionDenied, "access denied for volume "+volID, traceID)
			}
			if err := checkVolumeRWOConflict(volID, vref.ReadOnly, excludeSandboxID, allSandboxes, allAtts, traceID); err != nil {
				return err
			}
		}
	}

	// Validate ImageRef format (block CLI flag injection like "--privileged") and
	// private Artifact references (when referencing an artifact ID).
	imgRef := strings.TrimSpace(spec.ImageRef)
	if imgRef != "" {
		if strings.HasPrefix(imgRef, "-") || strings.ContainsAny(imgRef, " \t\r\n\x00") {
			return api.NewAPIError(api.ErrCodeBadRequest, "invalid image_ref: must not start with '-' or contain whitespace", traceID)
		}
		var art model.Artifact
		if err := d.Store.Get(ctx, model.KindArtifact, imgRef, &art); err == nil {
			if !p.IsAdmin() && art.Spec.Visibility != "public" && art.TenantID != p.TenantID {
				return api.NewAPIError(api.ErrCodePermissionDenied, "access denied for private artifact "+imgRef, traceID)
			}
		}
	}

	return nil
}

func checkVolumeRWOConflict(volID string, wantReadOnly bool, excludeSandboxID string, sandboxes []model.Sandbox, atts []model.VolumeAttachment, traceID string) error {
	for i := range sandboxes {
		s := &sandboxes[i]
		if s.IsDeleting() || s.ID == excludeSandboxID {
			continue
		}
		for _, v := range s.Spec.Volumes {
			if v.VolumeID != volID {
				continue
			}
			if !wantReadOnly || !v.ReadOnly {
				return api.NewAPIError(api.ErrCodeConflict, fmt.Sprintf("volume %s is already mounted by sandbox %s (RWO conflict)", volID, s.ID), traceID)
			}
		}
	}
	for i := range atts {
		a := &atts[i]
		if a.IsDeleting() || a.Spec.VolumeID != volID || a.Spec.SandboxID == excludeSandboxID {
			continue
		}
		if !wantReadOnly || !a.Spec.ReadOnly {
			return api.NewAPIError(api.ErrCodeConflict, fmt.Sprintf("volume %s is already attached to sandbox %s (RWO conflict)", volID, a.Spec.SandboxID), traceID)
		}
	}
	return nil
}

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
	if err := d.validateSandboxSpec(r.Context(), p, &req.Spec, "", TraceID(r)); err != nil {
		WriteError(w, r, err)
		return
	}

	unlock := d.lockTenantQuota(p.TenantID)
	defer unlock()

	if d.Quotas != nil {
		if err := d.Quotas.CheckSandboxQuota(r.Context(), p.TenantID, effectiveResourceVector(req.Spec.Resources), TraceID(r)); err != nil {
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
	if err := d.validateSandboxSpec(r.Context(), p, &req.Spec, "", TraceID(r)); err != nil {
		WriteError(w, r, err)
		return
	}
	if len(req.Spec.Volumes) > 0 && req.Count > 1 {
		for _, v := range req.Spec.Volumes {
			if !v.ReadOnly {
				WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "cannot attach read-write volume "+v.VolumeID+" to multiple sandboxes in bulk create", TraceID(r)))
				return
			}
		}
	}

	unlock := d.lockTenantQuota(p.TenantID)
	defer unlock()

	resp := api.BulkCreateSandboxesResponse{
		Created: make([]model.Sandbox, 0, req.Count),
	}
	traceID := TraceID(r)
	effReq := effectiveResourceVector(req.Spec.Resources)
	for i := 1; i <= req.Count; i++ {
		name := fmt.Sprintf("%s-%d", prefix, i)
		if d.Quotas != nil {
			if err := d.Quotas.CheckSandboxQuota(r.Context(), p.TenantID, effReq, traceID); err != nil {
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
			resp.Errors = append(resp.Errors, api.BulkItemError{ID: id, Error: "access denied for tenant"})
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
			if err := d.checkHibernateSupported(ctx, &sbx); err != nil {
				opErr = err
				break
			}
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
	p := d.PrincipalFrom(r)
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

	if req.Spec != nil {
		if err := d.validateSandboxSpec(r.Context(), p, req.Spec, id, TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
		unlock := d.lockTenantQuota(sbx.TenantID)
		defer unlock()
		if d.Quotas != nil {
			if err := d.Quotas.CheckSandboxUpdateQuota(r.Context(), sbx.TenantID, id, effectiveResourceVector(req.Spec.Resources), TraceID(r)); err != nil {
				WriteError(w, r, err)
				return
			}
		}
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

func (d *Deps) checkHibernateSupported(ctx context.Context, sbx *model.Sandbox) error {
	if sbx.Spec.Runtime == model.RuntimePodman {
		return fmt.Errorf("runtime podman does not support hibernate")
	}
	if sbx.Binding != nil && sbx.Binding.NodeID != "" {
		var node model.Node
		if err := d.Store.Get(ctx, model.KindNode, sbx.Binding.NodeID, &node); err == nil {
			for _, rc := range node.Status.Runtimes {
				if rc.Name == sbx.Spec.Runtime && !rc.SupportsHibernate {
					return fmt.Errorf("runtime %s does not support hibernate", sbx.Spec.Runtime)
				}
			}
		}
	}
	return nil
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
	if err := d.checkHibernateSupported(r.Context(), &sbx); err != nil {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, err.Error(), TraceID(r)))
		return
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

	if req.Rows < 0 || req.Rows > 1000 || req.Cols < 0 || req.Cols > 1000 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "rows and cols must be between 0 and 1000", TraceID(r)))
		return
	}

	timeout := 60 * time.Second
	if req.TimeoutSec > 0 {
		if req.TimeoutSec > 3600 {
			req.TimeoutSec = 3600
		}
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	d.RecordAudit(r, "sandbox.exec", model.KindSandbox, id, "ok", map[string]any{"command": req.Command[0]})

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

	// Ensure stream unblocks immediately if ctx times out or client disconnects.
	stopClose := context.AfterFunc(ctx, func() {
		_ = stream.Close()
	})
	defer stopClose()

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
			if ctx.Err() == context.DeadlineExceeded {
				resp.TimedOut = true
				break
			}
			if err == io.EOF {
				break
			}
			WriteJSON(w, http.StatusBadGateway, api.NewAPIError(api.ErrCodeServiceUnavailable, err.Error(), TraceID(r)))
			return
		}
		switch typ {
		case nodelink.FrameStdout:
			if rem := maxExecOutputBytes - len(resp.Stdout); rem > 0 {
				if len(payload) > rem {
					payload = payload[:rem]
				}
				resp.Stdout = append(resp.Stdout, payload...)
			}
		case nodelink.FrameStderr:
			if rem := maxExecOutputBytes - len(resp.Stderr); rem > 0 {
				if len(payload) > rem {
					payload = payload[:rem]
				}
				resp.Stderr = append(resp.Stderr, payload...)
			}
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
	if rows <= 0 || rows > 1000 {
		rows = 24
	}
	if cols <= 0 || cols > 1000 {
		cols = 80
	}

	d.RecordAudit(r, "sandbox.console", model.KindSandbox, id, "ok", nil)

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

	var acceptOpts *websocket.AcceptOptions
	if patterns := d.wsOriginPatterns(); len(patterns) > 0 {
		acceptOpts = &websocket.AcceptOptions{OriginPatterns: patterns}
	}
	ws, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		return
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Close the yamux stream as soon as the WebSocket or HTTP request ends so
	// ReadFrame unblocks promptly without leaking goroutines or remote PTYs.
	stopClose := context.AfterFunc(ctx, func() {
		_ = stream.Close()
	})
	defer stopClose()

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
				if err := json.Unmarshal(data, &resize); err == nil && resize.Rows > 0 && resize.Rows <= 1000 && resize.Cols > 0 && resize.Cols <= 1000 {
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
