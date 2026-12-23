package handlers

import (
	"net/http"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListArtifacts handles GET /api/v1/artifacts.
func (d *Deps) ListArtifacts(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Artifact](r.Context(), d.Store, model.KindArtifact, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.ArtifactList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateArtifact handles POST /api/v1/artifacts.
func (d *Deps) CreateArtifact(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateArtifactRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if req.Spec.Kind == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.kind is required", TraceID(r)))
		return
	}
	art := model.Artifact{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewArtifactID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
		},
		Spec: req.Spec,
		Status: model.ArtifactStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindArtifact, &art); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "artifact.create", model.KindArtifact, art.ID, "ok", map[string]any{"name": art.Name, "kind": art.Spec.Kind})
	WriteJSON(w, http.StatusCreated, art)
}

// GetArtifact handles GET /api/v1/artifacts/{id}.
func (d *Deps) GetArtifact(w http.ResponseWriter, r *http.Request) {
	var art model.Artifact
	if err := d.Store.Get(r.Context(), model.KindArtifact, r.PathValue("id"), &art); err != nil {
		WriteError(w, r, err)
		return
	}
	if art.Spec.Visibility != "public" && !d.RequireTenantAccess(w, r, art.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, art)
}

// DeleteArtifact handles DELETE /api/v1/artifacts/{id}.
func (d *Deps) DeleteArtifact(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var art model.Artifact
	if err := d.Store.Get(r.Context(), model.KindArtifact, id, &art); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, art.TenantID) {
		return
	}
	rv, err := d.Store.Delete(r.Context(), model.KindArtifact, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "artifact.delete", model.KindArtifact, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}
