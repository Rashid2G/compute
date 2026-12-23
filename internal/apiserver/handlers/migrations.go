package handlers

import (
	"net/http"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListMigrations handles GET /api/v1/migrations.
func (d *Deps) ListMigrations(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Migration](r.Context(), d.Store, model.KindMigration, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.MigrationList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateMigration handles POST /api/v1/migrations.
func (d *Deps) CreateMigration(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateMigrationRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Spec.SandboxID) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.sandbox_id is required", TraceID(r)))
		return
	}
	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, req.Spec.SandboxID, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "mig-" + req.Spec.SandboxID
	}
	if req.Spec.Strategy == "" {
		req.Spec.Strategy = model.MigrationStrategyCold
	}
	sourceNode := ""
	if sbx.Binding != nil {
		sourceNode = sbx.Binding.NodeID
	}
	mig := model.Migration{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewMigrationID(),
			Name:        name,
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
			Finalizers:  []string{model.FinalizerMigrationSource},
		},
		Spec: req.Spec,
		Status: model.MigrationStatus{
			Phase:        "Pending",
			SourceNodeID: sourceNode,
			TargetNodeID: req.Spec.TargetNodeID,
		},
	}
	if err := d.Store.Create(r.Context(), model.KindMigration, &mig); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "migration.create", model.KindMigration, mig.ID, "ok", map[string]any{"sandbox_id": req.Spec.SandboxID})
	WriteJSON(w, http.StatusCreated, mig)
}

// GetMigration handles GET /api/v1/migrations/{id}.
func (d *Deps) GetMigration(w http.ResponseWriter, r *http.Request) {
	var mig model.Migration
	if err := d.Store.Get(r.Context(), model.KindMigration, r.PathValue("id"), &mig); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, mig.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, mig)
}

// DeleteMigration handles DELETE /api/v1/migrations/{id}.
func (d *Deps) DeleteMigration(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var mig model.Migration
	if err := d.Store.Get(r.Context(), model.KindMigration, id, &mig); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, mig.TenantID) {
		return
	}
	deleted, rv, err := d.RequestDelete(r.Context(), model.KindMigration, id, &mig.ObjectMeta)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	action := "terminating"
	if deleted {
		action = "delete"
	}
	d.RecordAudit(r, "migration.delete", model.KindMigration, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
}
