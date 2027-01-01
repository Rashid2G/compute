package handlers

import (
	"net"
	"net/http"
	"path"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func normalizeIngressHostname(raw string) string {
	h := strings.TrimSpace(raw)
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		h = parsed
	}
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

func normalizeIngressPathPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "/"
	}
	cleaned := path.Clean("/" + trimmed)
	if !strings.HasPrefix(cleaned, "/") {
		return "/" + cleaned
	}
	return cleaned
}

func isReservedIngressHostname(normHost string) bool {
	if normHost == "" {
		return true
	}
	firstLabel, _, _ := strings.Cut(normHost, ".")
	switch firstLabel {
	case "api", "gui", "www":
		return true
	default:
		return false
	}
}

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
	if strings.TrimSpace(req.Spec.SandboxID) == "" || strings.TrimSpace(req.Spec.Hostname) == "" || req.Spec.TargetPort <= 0 || req.Spec.TargetPort > 65535 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.sandbox_id, spec.hostname, and valid spec.target_port (1-65535) are required", TraceID(r)))
		return
	}
	authMode := strings.ToLower(strings.TrimSpace(req.Spec.AuthMode))
	if authMode != "" && authMode != "none" && authMode != "token" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.auth_mode must be one of none, token", TraceID(r)))
		return
	}
	if req.Spec.TailscaleServe && !p.IsAdmin() {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required for tailscale_serve", TraceID(r)))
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

	normHost := normalizeIngressHostname(req.Spec.Hostname)
	if !p.IsAdmin() && isReservedIngressHostname(normHost) {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "hostname uses a reserved control-plane label", TraceID(r)))
		return
	}
	normPrefix := normalizeIngressPathPrefix(req.Spec.PathPrefix)
	existingRoutes, _, err := store.ListTyped[model.IngressRoute](r.Context(), d.Store, model.KindIngressRoute, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for i := range existingRoutes {
		er := &existingRoutes[i]
		if er.IsDeleting() {
			continue
		}
		if normalizeIngressHostname(er.Spec.Hostname) != normHost {
			continue
		}
		if er.TenantID != sbx.TenantID {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "hostname is already claimed by another tenant", TraceID(r)))
			return
		}
		if normalizeIngressPathPrefix(er.Spec.PathPrefix) == normPrefix {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "ingress route for hostname and path_prefix already exists", TraceID(r)))
			return
		}
	}

	req.Spec.Hostname = normHost
	route := model.IngressRoute{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewIngressRouteID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    sbx.TenantID,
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
	if strings.TrimSpace(req.Spec.SandboxID) == "" || req.Spec.ListenPort <= 0 || req.Spec.ListenPort > 65535 || req.Spec.TargetPort <= 0 || req.Spec.TargetPort > 65535 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.sandbox_id and valid listen_port/target_port (1-65535) are required", TraceID(r)))
		return
	}
	proto := strings.ToLower(strings.TrimSpace(req.Spec.Protocol))
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.protocol must be tcp or udp", TraceID(r)))
		return
	}
	req.Spec.Protocol = proto

	if !p.IsAdmin() {
		if req.Spec.ListenPort < 1024 {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required for privileged listen_port < 1024", TraceID(r)))
			return
		}
		if req.Spec.Public {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required for public port forwards", TraceID(r)))
			return
		}
	}

	var sbx model.Sandbox
	if err := d.Store.Get(r.Context(), model.KindSandbox, req.Spec.SandboxID, &sbx); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, sbx.TenantID) {
		return
	}

	pf := model.PortForward{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewPortForwardID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    sbx.TenantID,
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
