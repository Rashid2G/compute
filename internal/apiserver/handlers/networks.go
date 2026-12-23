package handlers

import (
	"net/http"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// ListNetworks handles GET /api/v1/networks.
func (d *Deps) ListNetworks(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Network](r.Context(), d.Store, model.KindNetwork, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.NetworkList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateNetwork handles POST /api/v1/networks.
func (d *Deps) CreateNetwork(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateNetworkRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if strings.TrimSpace(req.Spec.CIDR) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.cidr is required", TraceID(r)))
		return
	}
	if req.Spec.Mode == "" {
		req.Spec.Mode = model.NetworkModeIsolated
	}
	if d.Quotas != nil {
		if err := d.Quotas.CheckNetworkQuota(r.Context(), p.TenantID, TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	netObj := model.Network{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewNetworkID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
			Finalizers:  []string{model.FinalizerNetworkCleanup},
		},
		Spec: req.Spec,
		Status: model.NetworkStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindNetwork, &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "network.create", model.KindNetwork, netObj.ID, "ok", map[string]any{"name": netObj.Name, "cidr": netObj.Spec.CIDR})
	WriteJSON(w, http.StatusCreated, netObj)
}

// GetNetwork handles GET /api/v1/networks/{id}.
func (d *Deps) GetNetwork(w http.ResponseWriter, r *http.Request) {
	var netObj model.Network
	if err := d.Store.Get(r.Context(), model.KindNetwork, r.PathValue("id"), &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, netObj.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, netObj)
}

// DeleteNetwork handles DELETE /api/v1/networks/{id}.
func (d *Deps) DeleteNetwork(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var netObj model.Network
	if err := d.Store.Get(r.Context(), model.KindNetwork, id, &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, netObj.TenantID) {
		return
	}
	deleted, rv, err := d.RequestDelete(r.Context(), model.KindNetwork, id, &netObj.ObjectMeta)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	action := "terminating"
	if deleted {
		action = "delete"
	}
	d.RecordAudit(r, "network.delete", model.KindNetwork, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
}

// ListNetworkEndpoints handles GET /api/v1/networks/{id}/endpoints.
func (d *Deps) ListNetworkEndpoints(w http.ResponseWriter, r *http.Request) {
	netID := r.PathValue("id")
	var netObj model.Network
	if err := d.Store.Get(r.Context(), model.KindNetwork, netID, &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, netObj.TenantID) {
		return
	}
	all, rv, err := store.ListTyped[model.NetworkEndpoint](r.Context(), d.Store, model.KindNetworkEndpoint, store.ListFilter{TenantID: netObj.TenantID})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	filtered := make([]model.NetworkEndpoint, 0)
	for i := range all {
		if all[i].Spec.NetworkID == netID {
			filtered = append(filtered, all[i])
		}
	}
	WriteJSON(w, http.StatusOK, api.NetworkEndpointList{Items: filtered, ResourceVersion: rv, Total: len(filtered)})
}
