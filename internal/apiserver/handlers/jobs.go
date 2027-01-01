package handlers

import (
	"net/http"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListJobs handles GET /api/v1/jobs.
func (d *Deps) ListJobs(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Job](r.Context(), d.Store, model.KindJob, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.JobList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateJob handles POST /api/v1/jobs.
func (d *Deps) CreateJob(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateJobRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if req.Spec.Retries < 0 || req.Spec.Retries > 10 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.retries must be between 0 and 10", TraceID(r)))
		return
	}
	if err := d.validateSandboxSpec(r.Context(), p, &req.Spec.Template, "", TraceID(r)); err != nil {
		WriteError(w, r, err)
		return
	}

	unlock := d.lockTenantQuota(p.TenantID)
	defer unlock()

	if d.Quotas != nil {
		if err := d.Quotas.CheckSandboxQuota(r.Context(), p.TenantID, effectiveResourceVector(req.Spec.Template.Resources), TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	job := model.Job{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewJobID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
		},
		Spec: req.Spec,
		Status: model.JobStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindJob, &job); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "job.create", model.KindJob, job.ID, "ok", map[string]any{"name": job.Name})
	WriteJSON(w, http.StatusCreated, job)
}

// GetJob handles GET /api/v1/jobs/{id}.
func (d *Deps) GetJob(w http.ResponseWriter, r *http.Request) {
	var job model.Job
	if err := d.Store.Get(r.Context(), model.KindJob, r.PathValue("id"), &job); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, job.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, job)
}

// DeleteJob handles DELETE /api/v1/jobs/{id}.
func (d *Deps) DeleteJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var job model.Job
	if err := d.Store.Get(r.Context(), model.KindJob, id, &job); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, job.TenantID) {
		return
	}
	if job.Status.ActiveSandboxID != "" {
		var activeSbx model.Sandbox
		if err := d.Store.Get(r.Context(), model.KindSandbox, job.Status.ActiveSandboxID, &activeSbx); err == nil && activeSbx.TenantID == job.TenantID {
			_, _, _ = d.requestSandboxDelete(r.Context(), &activeSbx)
		}
	}
	deleted, rv, err := d.RequestDelete(r.Context(), model.KindJob, id, &job.ObjectMeta)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	action := "terminating"
	if deleted {
		action = "delete"
	}
	d.RecordAudit(r, "job.delete", model.KindJob, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
}
