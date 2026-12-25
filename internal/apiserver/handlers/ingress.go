package handlers

import (
	"net/http"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListIngress handles GET /api/v1/ingress.
func (d *Deps) ListIngress(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.IngressRoute](r.Context(), d.Store, model.KindIngressRoute, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.IngressRouteList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateIngress handles POST /api/v1/ingress.
func (d *Deps) CreateIngress(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateIngressRouteRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if strings.TrimSpace(req.Spec.SandboxID) == "" || strings.TrimSpace(req.Spec.Hostname) == "" || req.Spec.TargetPort <= 0 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.sandbox_id, spec.hostname, and positive spec.target_port are required", TraceID(r)))
		return
	}
	route := model.IngressRoute{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewIngressRouteID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
		},
		Spec: req.Spec,
		Status: model.IngressRouteStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindIngressRoute, &route); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "ingress.create", model.KindIngressRoute, route.ID, "ok", map[string]any{"hostname": route.Spec.Hostname})
	WriteJSON(w, http.StatusCreated, route)
}

// DeleteIngress handles DELETE /api/v1/ingress/{id}.
func (d *Deps) DeleteIngress(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var route model.IngressRoute
	if err := d.Store.Get(r.Context(), model.KindIngressRoute, id, &route); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, route.TenantID) {
		return
	}
	rv, err := d.Store.Delete(r.Context(), model.KindIngressRoute, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "ingress.delete", model.KindIngressRoute, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}

// ListPortForwards handles GET /api/v1/port-forwards.
func (d *Deps) ListPortForwards(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.PortForward](r.Context(), d.Store, model.KindPortForward, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.PortForwardList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreatePortForward handles POST /api/v1/port-forwards.
func (d *Deps) CreatePortForward(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreatePortForwardRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if strings.TrimSpace(req.Spec.SandboxID) == "" || req.Spec.ListenPort <= 0 || req.Spec.TargetPort <= 0 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.sandbox_id, listen_port, and target_port are required", TraceID(r)))
		return
	}
	if req.Spec.Protocol == "" {
		req.Spec.Protocol = "tcp"
	}
	pf := model.PortForward{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewPortForwardID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
		},
		Spec: req.Spec,
		Status: model.PortForwardStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindPortForward, &pf); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "port_forward.create", model.KindPortForward, pf.ID, "ok", map[string]any{"listen_port": pf.Spec.ListenPort})
	WriteJSON(w, http.StatusCreated, pf)
}

// DeletePortForward handles DELETE /api/v1/port-forwards/{id}.
func (d *Deps) DeletePortForward(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var pf model.PortForward
	if err := d.Store.Get(r.Context(), model.KindPortForward, id, &pf); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, pf.TenantID) {
		return
	}
	rv, err := d.Store.Delete(r.Context(), model.KindPortForward, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "port_forward.delete", model.KindPortForward, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}
