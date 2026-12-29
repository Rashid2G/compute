package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListVolumes handles GET /api/v1/volumes.
func (d *Deps) ListVolumes(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Volume](r.Context(), d.Store, model.KindVolume, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.VolumeList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateVolume handles POST /api/v1/volumes.
func (d *Deps) CreateVolume(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateVolumeRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if req.Spec.SizeMB <= 0 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.size_mb must be positive", TraceID(r)))
		return
	}
	if d.Quotas != nil {
		if err := d.Quotas.CheckVolumeQuota(r.Context(), p.TenantID, req.Spec.SizeMB, TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	vol := model.Volume{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewVolumeID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
			Finalizers:  []string{model.FinalizerStorageCleanup},
		},
		Spec: req.Spec,
		Status: model.VolumeStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindVolume, &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "volume.create", model.KindVolume, vol.ID, "ok", map[string]any{"name": vol.Name, "size_mb": vol.Spec.SizeMB})
	WriteJSON(w, http.StatusCreated, vol)
}

// GetVolume handles GET /api/v1/volumes/{id}.
func (d *Deps) GetVolume(w http.ResponseWriter, r *http.Request) {
	var vol model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, r.PathValue("id"), &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, vol.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, vol)
}

// ResizeVolume handles PATCH /api/v1/volumes/{id}/resize.
func (d *Deps) ResizeVolume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req api.ResizeVolumeRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	var vol model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, id, &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, vol.TenantID) {
		return
	}
	if req.SizeMB <= vol.Spec.SizeMB {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "new size_mb must be greater than current size_mb", TraceID(r)))
		return
	}
	rv := vol.ResourceVersion
	if req.ResourceVersion != nil {
		rv = *req.ResourceVersion
	}
	if d.Quotas != nil {
		if err := d.Quotas.CheckVolumeQuota(r.Context(), vol.TenantID, req.SizeMB-vol.Spec.SizeMB, TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if _, err := d.Store.UpdateSpec(r.Context(), model.KindVolume, id, rv, func(cur json.RawMessage) (any, error) {
		var spec model.VolumeSpec
		if err := json.Unmarshal(cur, &spec); err != nil {
			return nil, err
		}
		spec.SizeMB = req.SizeMB
		return spec, nil
	}); err != nil {
		WriteError(w, r, err)
		return
	}
	var updated model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, id, &updated); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "volume.resize", model.KindVolume, id, "ok", map[string]any{"size_mb": req.SizeMB})
	WriteJSON(w, http.StatusOK, updated)
}

// DeleteVolume handles DELETE /api/v1/volumes/{id}.
func (d *Deps) DeleteVolume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var vol model.Volume
		if err := d.Store.Get(r.Context(), model.KindVolume, id, &vol); err != nil {
			WriteError(w, r, err)
			return
		}
		if !d.RequireTenantAccess(w, r, vol.TenantID) {
			return
		}
		if vol.HasFinalizer(model.FinalizerVolumeInUse) {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "volume is currently attached", TraceID(r)))
			return
		}
		deleted, rv, err := d.RequestDelete(r.Context(), model.KindVolume, id, &vol.ObjectMeta)
		if err != nil {
			if errors.Is(err, store.ErrConflict) && attempt+1 < maxAttempts {
				continue
			}
			WriteError(w, r, err)
			return
		}
		action := "terminating"
		if deleted {
			action = "delete"
		}
		d.RecordAudit(r, "volume.delete", model.KindVolume, id, "ok", nil)
		WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
		return
	}
}

// CreateVolumeSnapshot handles POST /api/v1/volumes/{id}/snapshots.
func (d *Deps) CreateVolumeSnapshot(w http.ResponseWriter, r *http.Request) {
	volID := r.PathValue("id")
	var vol model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, volID, &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, vol.TenantID) {
		return
	}
	var req api.CreateVolumeSnapshotRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	nodeID := ""
	if vol.Binding != nil {
		nodeID = vol.Binding.NodeID
	}
	snap := model.VolumeSnapshot{
		ObjectMeta: model.ObjectMeta{
			ID:       store.NewVolumeSnapshotID(),
			Name:     strings.TrimSpace(req.Name),
			TenantID: vol.TenantID,
			Labels:   req.Labels,
		},
		Spec: model.VolumeSnapshotSpec{
			VolumeID:    volID,
			NodeID:      nodeID,
			Description: req.Description,
		},
		Status: model.VolumeSnapshotStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindVolumeSnapshot, &snap); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "volume.snapshot", model.KindVolumeSnapshot, snap.ID, "ok", map[string]any{"volume_id": volID})
	WriteJSON(w, http.StatusCreated, snap)
}

// ListVolumeSnapshots handles GET /api/v1/volumes/{id}/snapshots.
func (d *Deps) ListVolumeSnapshots(w http.ResponseWriter, r *http.Request) {
	volID := r.PathValue("id")
	var vol model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, volID, &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, vol.TenantID) {
		return
	}
	all, rv, err := store.ListTyped[model.VolumeSnapshot](r.Context(), d.Store, model.KindVolumeSnapshot, store.ListFilter{TenantID: vol.TenantID})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	filtered := make([]model.VolumeSnapshot, 0)
	for i := range all {
		if all[i].Spec.VolumeID == volID {
			filtered = append(filtered, all[i])
		}
	}
	WriteJSON(w, http.StatusOK, api.VolumeSnapshotList{Items: filtered, ResourceVersion: rv, Total: len(filtered)})
}

// AttachVolume handles POST /api/v1/volumes/{id}/attach.
func (d *Deps) AttachVolume(w http.ResponseWriter, r *http.Request) {
	volID := r.PathValue("id")
	var vol model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, volID, &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, vol.TenantID) {
		return
	}
	var req api.AttachVolumeRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.SandboxID) == "" || strings.TrimSpace(req.MountPath) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "sandbox_id and mount_path are required", TraceID(r)))
		return
	}
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, req.SandboxID, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	nodeID := ""
	if sbx.Binding != nil {
		nodeID = sbx.Binding.NodeID
	} else if vol.Binding != nil {
		nodeID = vol.Binding.NodeID
	}
	att := model.VolumeAttachment{
		ObjectMeta: model.ObjectMeta{
			ID:       store.NewVolumeAttachmentID(),
			Name:     volID + "-" + req.SandboxID,
			TenantID: vol.TenantID,
		},
		Spec: model.VolumeAttachmentSpec{
			VolumeID:  volID,
			SandboxID: req.SandboxID,
			NodeID:    nodeID,
			MountPath: req.MountPath,
			ReadOnly:  req.ReadOnly,
		},
	}
	if err := d.Store.Create(r.Context(), model.KindVolumeAttachment, &att); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "volume.attach", model.KindVolumeAttachment, att.ID, "ok", map[string]any{"volume_id": volID, "sandbox_id": req.SandboxID})
	WriteJSON(w, http.StatusCreated, att)
}

// DetachVolume handles POST /api/v1/volumes/{id}/detach.
func (d *Deps) DetachVolume(w http.ResponseWriter, r *http.Request) {
	volID := r.PathValue("id")
	var vol model.Volume
	if err := d.Store.Get(r.Context(), model.KindVolume, volID, &vol); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, vol.TenantID) {
		return
	}
	var req struct {
		SandboxID string `json:"sandbox_id"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = r.Body.Close()
	}
	atts, _, err := store.ListTyped[model.VolumeAttachment](r.Context(), d.Store, model.KindVolumeAttachment, store.ListFilter{TenantID: vol.TenantID})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	removed := 0
	var lastRV int64
	for i := range atts {
		if atts[i].Spec.VolumeID != volID {
			continue
		}
		if req.SandboxID != "" && atts[i].Spec.SandboxID != req.SandboxID {
			continue
		}
		rv, err := d.Store.Delete(r.Context(), model.KindVolumeAttachment, atts[i].ID)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		lastRV = rv
		removed++
	}
	d.RecordAudit(r, "volume.detach", model.KindVolume, volID, "ok", map[string]any{"removed": removed})
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "detach", ResourceID: volID, ResourceVersion: lastRV})
}
